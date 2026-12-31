// One-click install / upgrade / uninstall of catalog extensions (opt-out).
//
// Two independent gates protect these endpoints:
//
//  1. Operator switch. INSTALLER_ENABLED is only set — and the pod only gets a
//     ServiceAccount bound to a (cluster-admin by default) ClusterRole — when
//     the chart's installer.enabled is true (the default). Operators who opt
//     out get neither: the endpoints refuse every request and the pod has no
//     Kubernetes rights to install anything anyway. The binary itself fails
//     closed when the variable is unset.
//  2. Per-request admin check. The caller's token is forwarded to core's
//     self-access reviews (POST /v1/self-access-reviews, falling back to
//     /v1/permissions on cores that can't answer them); only users allowed to
//     create plugins cluster-wide (the admin role by default) may install or
//     upgrade. Core validates the token, so the plugin never trusts
//     client-supplied identity.
//
// The client sends {type, name}, and optionally a version, which must be a
// release of the entry's catalog channel. The chart reference, release name
// and namespace are resolved from the cached hub catalog, so the endpoint
// cannot be used to deploy or remove arbitrary releases. Uninstalling a
// provider that still has instances requires an explicit confirmation phrase,
// enforced here rather than only in the UI.
//
// Before Helm runs, install and upgrade check that the chart works with the
// OpenEverest in the cluster (see compat.go): the installer runs Helm with
// cluster-wide rights, so it must not apply a chart that core will reject or
// misread. An incompatible release is refused unless the request
// acknowledges it.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/openeverest/openeverest/api/v2/contract"
	oecorev1 "github.com/openeverest/openeverest/api/v2/core/v1"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/cli"
	"helm.sh/helm/v3/pkg/kube"
	"helm.sh/helm/v3/pkg/registry"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage/driver"
	"helm.sh/helm/v3/pkg/strvals"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/dynamic"
)

const (
	helmOperationTimeout = 5 * time.Minute
	helmDriver           = "secret"
	maxActionBodyBytes   = 4 * 1024
)

// selfChartName is the name of plugin-hub's own chart. The catalog entry whose
// chart has this name is plugin-hub itself, whichever release runs it.
const selfChartName = "plugin-hub"

type installer struct {
	enabled bool
	// selfRelease/selfNamespace identify the Helm release that runs this pod,
	// which the installer refuses to modify (an upgrade would restart the pod
	// mid-operation and could silently flip installer.enabled). When
	// plugin-hub is a subchart, it is the parent's release, for example
	// OpenEverest's own.
	selfRelease   string
	selfNamespace string
	// selfChartVersion/selfAppVersion are the plugin-hub chart's versions,
	// which differ from the release's chart when plugin-hub is a subchart.
	// Helm does not keep subcharts in the stored release, so the chart passes
	// them in.
	selfChartVersion string
	selfAppVersion   string
	// selfImageTag is the image tag the chart runs; an image-only update
	// changes it but not the chart.
	selfImageTag string
	// selfTemplatePath is the chart's .Template.BasePath, which locates
	// plugin-hub's values in its parent chart.
	selfTemplatePath string
	// coreChartRepo is where the chart plugin-hub is bundled in is pulled
	// from to update the image (see selfupdate.go). Empty picks one by the
	// chart's version (coreChartRepoFor).
	coreChartRepo string

	settings *cli.EnvSettings
	registry *registry.Client
	// crds reads core CRDs, which carry the compatibility window.
	crds func() (crdGetter, error)
	// Helm operations are serialized: this is an admin-only, low-traffic path
	// and serializing avoids racing two operations on the same release.
	mu sync.Mutex
	// Dynamic client used for cluster-wide prerequisite discovery and
	// provider-in-use checks. Tests replace it with a fake client.
	dynamicClient func() (dynamic.Interface, error)
	// releaseConfig builds the Helm configuration that reads a namespace's
	// releases. Nil is actionConfig; tests replace it.
	releaseConfig func(namespace string) (*action.Configuration, error)
	// helmConfig builds the Helm configuration that installs, upgrades and
	// uninstalls in a namespace. Nil builds one for the cluster; tests
	// replace it.
	helmConfig func(namespace string) (*action.Configuration, error)
}

func newInstaller() *installer {
	inst := &installer{
		enabled:          strings.EqualFold(os.Getenv("INSTALLER_ENABLED"), "true"),
		selfRelease:      os.Getenv("PLUGIN_HUB_RELEASE_NAME"),
		selfNamespace:    os.Getenv("POD_NAMESPACE"),
		selfChartVersion: os.Getenv("PLUGIN_HUB_CHART_VERSION"),
		selfAppVersion:   os.Getenv("PLUGIN_HUB_APP_VERSION"),
		selfImageTag:     os.Getenv("PLUGIN_HUB_IMAGE_TAG"),
		selfTemplatePath: os.Getenv("PLUGIN_HUB_TEMPLATE_PATH"),
		coreChartRepo:    os.Getenv("PLUGIN_HUB_CORE_CHART_REPO"),
		crds:             clusterCRDGetter,
		dynamicClient:    clusterDynamicClient,
	}
	if !inst.enabled {
		return inst
	}
	inst.settings = cli.New()
	rc, err := registry.NewClient(
		registry.ClientOptCredentialsFile(inst.settings.RegistryConfig),
		registry.ClientOptWriter(io.Discard),
	)
	if err != nil {
		log.Printf("installer: disabling, failed to create registry client: %v", err)
		inst.enabled = false
		return inst
	}
	inst.registry = rc
	return inst
}

func (i *installer) actionConfig(namespace string) (*action.Configuration, error) {
	if namespace == "" {
		return nil, errors.New("the namespace OpenEverest runs in is unknown: set openeverest.namespace (" +
			openeverestNamespaceEnv + "), or " + podNamespaceEnv)
	}
	if i.helmConfig != nil {
		return i.helmConfig(namespace)
	}
	flags := genericclioptions.NewConfigFlags(false)
	flags.Namespace = &namespace
	cfg := new(action.Configuration)
	if err := cfg.Init(flags, namespace, helmDriver, func(format string, v ...any) {}); err != nil {
		return nil, err
	}
	cfg.RegistryClient = i.registry
	if kc, ok := cfg.KubeClient.(*kube.Client); ok {
		cfg.KubeClient = &hookLogClient{Client: kc}
	}
	return cfg, nil
}

// ---------------------------------------------------------------------------
// Admin check
// ---------------------------------------------------------------------------

type callerIdentity struct {
	subject  string
	canAdmin bool
}

// resolveCaller asks core whether the caller may install plugins. Core
// validates the token. A missing, rejected or unprivileged token is "not
// allowed"; any failure, including a core that can answer neither check, is
// "not allowed" and reported.
func resolveCaller(authHeader string) (callerIdentity, error) {
	if authHeader == "" {
		return callerIdentity{}, nil
	}
	canAdmin, err := reviewCreatePlugin(authHeader, clusterName())
	if err == nil {
		return callerIdentity{subject: callerSubject(authHeader, ""), canAdmin: canAdmin}, nil
	}
	if !errors.Is(err, errReviewUnsupported) {
		return callerIdentity{}, err
	}
	id, err := legacyPermissions(authHeader)
	if errors.Is(err, errPermissionsGone) {
		// Fail closed: nobody is an admin until core can say who is.
		return callerIdentity{}, errors.New("OpenEverest core supports neither createPlugin " +
			"self-access reviews nor GET /v1/permissions, so no caller can be authorized")
	}
	if err != nil {
		return callerIdentity{}, err
	}
	id.subject = callerSubject(authHeader, id.subject)
	return id, nil
}

// installReviewID matches the single item of the install review.
const installReviewID = "install"

var (
	// errReviewUnsupported means core can't answer the createPlugin review:
	// it predates self-access reviews or the createPlugin pseudo-operation.
	errReviewUnsupported = errors.New("core does not answer createPlugin self-access reviews")
	// errPermissionsGone means core no longer serves GET /v1/permissions.
	errPermissionsGone = errors.New("core does not serve GET /v1/permissions")
)

type selfAccessReviewItem struct {
	ID        string            `json:"id"`
	Operation string            `json:"operation"`
	Params    map[string]string `json:"params,omitempty"`
}

type selfAccessReviewError struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
}

type selfAccessReviewAnswer struct {
	ID       string                 `json:"id"`
	Decision string                 `json:"decision,omitempty"`
	Scope    string                 `json:"scope,omitempty"`
	Error    *selfAccessReviewError `json:"error,omitempty"`
}

// reviewCreatePlugin asks core's self-access reviews whether the caller may
// create every plugin in the cluster: one createPlugin item that binds the
// cluster and leaves the name out, so core answers a scope. Only "all" is
// the cluster-wide grant installing arbitrary catalog charts needs; "some"
// and "none", like a denial, are not. It returns errReviewUnsupported when
// core can't answer the item, so the caller falls back to /v1/permissions.
func reviewCreatePlugin(authHeader, cluster string) (bool, error) {
	body, err := json.Marshal(map[string]any{"items": []selfAccessReviewItem{{
		ID:        installReviewID,
		Operation: "createPlugin",
		Params:    map[string]string{"cluster": cluster},
	}}})
	if err != nil {
		return false, err
	}
	base := openeverestURL()
	if base == "" {
		return false, errNoCoreURL
	}
	req, err := http.NewRequest(http.MethodPost, base+"/v1/self-access-reviews", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: everestCallTimeout}).Do(req)
	if err != nil {
		return false, coreRequestError(base, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return false, errReviewUnsupported
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests:
		if after := resp.Header.Get("Retry-After"); after != "" {
			return false, fmt.Errorf("self-access review rate limited, retry after %s seconds", after)
		}
		return false, errors.New("self-access review rate limited")
	case resp.StatusCode/100 != 2:
		return false, fmt.Errorf("self-access review returned status %d", resp.StatusCode)
	}
	var review struct {
		Items []selfAccessReviewAnswer `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&review); err != nil {
		return false, fmt.Errorf("decode self-access review: %w", err)
	}
	for _, answer := range review.Items {
		if answer.ID == installReviewID {
			return evaluateInstallReview(answer)
		}
	}
	return false, errors.New("self-access review did not answer the install item")
}

// evaluateInstallReview reads the answer to the createPlugin item.
func evaluateInstallReview(answer selfAccessReviewAnswer) (bool, error) {
	if answer.Scope != "" {
		return answer.Scope == "all", nil
	}
	if answer.Decision != "error" {
		// A bound decision ("denied", or anything else core answers for an
		// item that leaves the name out) is not the cluster-wide grant.
		return false, nil
	}
	if answer.Error == nil {
		return false, errors.New("self-access review answered error without a reason")
	}
	// Cores without createPlugin answer the unknown operation NotImplemented;
	// older ones answer it InvalidRequest.
	if answer.Error.Field == "operation" &&
		(answer.Error.Reason == "NotImplemented" || answer.Error.Reason == "InvalidRequest") {
		return false, errReviewUnsupported
	}
	return false, fmt.Errorf("self-access review could not answer (%s): %s", answer.Error.Reason, answer.Error.Message)
}

// legacyPermissions is the admin check for cores that don't answer the
// createPlugin review: it reads the caller's policy from GET /v1/permissions.
func legacyPermissions(authHeader string) (callerIdentity, error) {
	base := openeverestURL()
	if base == "" {
		return callerIdentity{}, errNoCoreURL
	}
	req, err := http.NewRequest(http.MethodGet, base+"/v1/permissions", nil)
	if err != nil {
		return callerIdentity{}, err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Accept", "application/json")
	resp, err := (&http.Client{Timeout: everestCallTimeout}).Do(req)
	if err != nil {
		return callerIdentity{}, coreRequestError(base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return callerIdentity{}, errPermissionsGone
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return callerIdentity{}, nil
	}
	if resp.StatusCode/100 != 2 {
		return callerIdentity{}, fmt.Errorf("permissions endpoint returned status %d", resp.StatusCode)
	}
	var payload struct {
		Enabled     bool       `json:"enabled"`
		Permissions [][]string `json:"permissions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return callerIdentity{}, fmt.Errorf("decode permissions: %w", err)
	}
	return evaluatePermissions(payload.Enabled, payload.Permissions, clusterName()), nil
}

// callerSubject names the caller in audit logs: the "sub" claim of the
// forwarded JWT, else the subject the legacy permissions named, else
// "unknown". The token's signature is not checked here; core checked it when
// it answered, and the subject is only logged.
func callerSubject(authHeader, fallback string) string {
	if sub := tokenSubject(authHeader); sub != "" {
		return sub
	}
	if fallback != "" {
		return fallback
	}
	return "unknown"
}

// tokenSubject decodes the "sub" claim of a bearer JWT without verifying it.
func tokenSubject(authHeader string) string {
	token, ok := strings.CutPrefix(authHeader, "Bearer ")
	if !ok {
		return ""
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Subject string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	return claims.Subject
}

// evaluatePermissions mirrors core's install gate (spec 003 §11.1): creating
// plugins at cluster scope. With RBAC disabled core lets every authenticated
// user do everything, so a successful (authenticated) call is enough.
func evaluatePermissions(rbacEnabled bool, perms [][]string, cluster string) callerIdentity {
	id := callerIdentity{}
	for _, p := range perms {
		if len(p) == 4 && id.subject == "" {
			id.subject = p[0]
		}
	}
	if !rbacEnabled {
		id.canAdmin = true
		return id
	}
	for _, p := range perms {
		if len(p) != 4 {
			continue
		}
		resource, action, object := p[1], p[2], p[3]
		if (resource == "plugins" || resource == "*") &&
			(action == "create" || action == "*") &&
			isClusterWideObject(object, cluster) {
			id.canAdmin = true
			return id
		}
	}
	return id
}

// isClusterWideObject accepts "*", "*/*", "<cluster>/*", ... — i.e. a policy
// object that is not narrowed to a specific named plugin.
func isClusterWideObject(object, cluster string) bool {
	parts := strings.Split(object, "/")
	for idx, part := range parts {
		if part == "*" || (idx == 0 && part == cluster && len(parts) > 1) {
			continue
		}
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// Catalog resolution
// ---------------------------------------------------------------------------

type installTarget struct {
	Type     string
	Name     string
	ChartRef string
	// Version is the head of the default channel, its newest release.
	Version string
	// Releases lists the channel's releases, newest first.
	Releases  []catalogRelease
	Release   string
	Namespace string
	// DefaultValues are the Helm values the catalog installs the chart with.
	DefaultValues map[string]any
	// ProviderName is the Provider CR name instances reference via
	// spec.providerRef.name; it can differ from the catalog name.
	ProviderName string
	// RootObjectNames are the names the core chart's list of acknowledged
	// extensions refers to this extension by.
	RootObjectNames []string
}

func resolveTarget(index extensionIndex, extType, name string) (installTarget, error) {
	for _, ext := range index.Extensions {
		if ext.Type != extType || ext.Name != name {
			continue
		}
		if ext.Access == "gated" {
			return installTarget{}, errors.New("gated extensions cannot be installed from the hub")
		}
		return targetFromEntry(ext)
	}
	return installTarget{}, fmt.Errorf("%s %q not found in the hub catalog", extType, name)
}

func targetFromEntry(ext extensionSummary) (installTarget, error) {
	var install struct {
		Helm struct {
			ReleaseName   string         `json:"releaseName"`
			Namespace     string         `json:"namespace"`
			DefaultValues map[string]any `json:"defaultValues"`
		} `json:"helm"`
	}
	_, channel, err := decodeChannel(ext)
	if err != nil {
		return installTarget{}, err
	}
	if err := remarshal(ext.Install, &install); err != nil {
		return installTarget{}, fmt.Errorf("invalid install spec: %w", err)
	}
	target := installTarget{
		Type:            ext.Type,
		Name:            ext.Name,
		ChartRef:        channel.Ref,
		Version:         channel.head(),
		Releases:        channel.releases(),
		Release:         install.Helm.ReleaseName,
		Namespace:       install.Helm.Namespace,
		RootObjectNames: rootObjectNames(ext),
	}
	if target.DefaultValues, err = helmValues(install.Helm.DefaultValues); err != nil {
		return installTarget{}, fmt.Errorf("invalid defaultValues: %w", err)
	}
	if target.Release == "" {
		target.Release = ext.Name
	}
	if target.Namespace == "" {
		// Extensions go where core runs unless the catalog names a namespace.
		target.Namespace = coreNamespace()
	}
	if ext.Type == "provider" {
		target.ProviderName = ext.Name
		if name, ok := ext.Provider["providerName"].(string); ok && name != "" {
			target.ProviderName = name
		}
	}
	return target, nil
}

// helmValues turns a catalog entry's defaultValues into Helm values. A scalar's
// key is a `--set` path such as "image.tag"; maps are already nested values.
func helmValues(raw map[string]any) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	values := map[string]any{}
	for key, value := range raw {
		switch v := value.(type) {
		case map[string]any, []any:
			values = chartutil.CoalesceTables(values, map[string]any{key: v})
		default:
			set := key + "=" + strings.ReplaceAll(fmt.Sprint(v), ",", `\,`)
			if err := strvals.ParseInto(set, values); err != nil {
				return nil, err
			}
		}
	}
	return values, nil
}

// ---------------------------------------------------------------------------
// Helm operations
// ---------------------------------------------------------------------------

type releaseInfo struct {
	Release      string `json:"release"`
	Namespace    string `json:"namespace"`
	ChartVersion string `json:"chartVersion"`
	AppVersion   string `json:"appVersion,omitempty"`
	Status       string `json:"status"`
	// FailedInstall is set when the release was never deployed: its first
	// install failed. Installing again replaces it.
	FailedInstall bool `json:"failedInstall,omitempty"`
	// OwnershipConflict is set when the catalog's release coordinate names a
	// Helm release whose chart is unrelated to the catalog entry.
	OwnershipConflict string `json:"ownershipConflict,omitempty"`
}

func toReleaseInfo(rel *release.Release) releaseInfo {
	info := releaseInfo{Release: rel.Name, Namespace: rel.Namespace}
	if rel.Info != nil {
		info.Status = rel.Info.Status.String()
	}
	if rel.Chart != nil && rel.Chart.Metadata != nil {
		info.ChartVersion = rel.Chart.Metadata.Version
		info.AppVersion = rel.Chart.Metadata.AppVersion
	}
	return info
}

// isSelf reports whether t is plugin-hub itself. It matches by chart, because
// as a subchart plugin-hub runs in its parent's release, whose name and
// namespace differ from the catalog's.
func (i *installer) isSelf(t installTarget) bool {
	if isOwnChart(t.ChartRef) {
		return true
	}
	return i.selfRelease != "" && t.Release == i.selfRelease &&
		(i.selfNamespace == "" || t.Namespace == i.selfNamespace)
}

// isOwnChart reports whether ref is plugin-hub's own chart.
func isOwnChart(ref string) bool {
	return chartName(ref) == selfChartName
}

// chartName is the last path element of a chart reference, without a tag or
// digest: oci://ghcr.io/openeverest/charts/plugin-hub:0.1.2 → plugin-hub.
func chartName(ref string) string {
	ref = strings.TrimSuffix(ref, "/")
	if idx := strings.LastIndex(ref, "/"); idx >= 0 {
		ref = ref[idx+1:]
	}
	if idx := strings.IndexAny(ref, ":@"); idx >= 0 {
		ref = ref[:idx]
	}
	return ref
}

// selfKey is the "<type>:<name>" key of plugin-hub's own catalog entry, "" if
// the catalog has none.
func (i *installer) selfKey(index extensionIndex) string {
	for _, ext := range index.Extensions {
		if t, err := targetFromEntry(ext); err == nil && i.isSelf(t) {
			return ext.Type + ":" + ext.Name
		}
	}
	return ""
}

// selfReleaseInfo describes rel, the release that runs this pod, with the
// plugin-hub chart's versions rather than the release chart's: as a subchart
// the release's chart is the parent's.
func (i *installer) selfReleaseInfo(rel *release.Release) releaseInfo {
	info := toReleaseInfo(rel)
	isRoot := rel.Chart != nil && rel.Chart.Metadata != nil && rel.Chart.Metadata.Name == selfChartName
	if i.selfChartVersion != "" || !isRoot {
		info.ChartVersion = i.selfChartVersion
		info.AppVersion = i.selfAppVersion
	}
	if v := i.runningVersion(); v != "" {
		info.AppVersion = v
	}
	return info
}

func (i *installer) loadChart(opts *action.ChartPathOptions, ref string) (*chart.Chart, error) {
	path, err := opts.LocateChart(ref, i.settings)
	if err != nil {
		return nil, fmt.Errorf("pull chart %s@%s: %w", ref, opts.Version, err)
	}
	return loader.Load(path)
}

// compatCheck reads the window the cluster serves to t's type of extension and
// checks the catalog's releases of t against it.
func (i *installer) compatCheck(ctx context.Context, t installTarget) (compatCheck, error) {
	get, err := i.crds()
	if err != nil {
		return compatCheck{}, fmt.Errorf("could not read the OpenEverest version: %w", err)
	}
	crds, err := readCoreCRDs(ctx, get, coreCRDsFor(t.Type))
	if err != nil {
		return compatCheck{}, fmt.Errorf("could not read the OpenEverest version: %w", err)
	}
	w, ok := crds.windowFor(t.Type)
	if !ok {
		log.Printf("installer: none of %s is in the cluster; %s is not checked for compatibility",
			strings.Join(coreCRDsFor(t.Type), ", "), t.Name)
		return compatCheck{}, nil
	}
	acknowledged := w.acknowledgedByCore(t.RootObjectNames)
	unstampedAllowed := isOwnChart(t.ChartRef)
	return compatCheck{
		window: w, checked: true, acknowledged: acknowledged, unstampedAllowed: unstampedAllowed,
		verdicts: verdicts(t.Releases, w, acknowledged, unstampedAllowed),
	}, nil
}

// prepareChart picks the release to install, pulls it and checks its stamp.
// installed is the chart version of the release being upgraded, "" on
// install. It returns the chart and the values to pass to Helm.
func (i *installer) prepareChart(ctx context.Context, opts *action.ChartPathOptions, t installTarget,
	req actionRequest, installed string) (*chart.Chart, map[string]any, error) {
	check, err := i.compatCheck(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	version, err := pickVersion(t, req.Version, check)
	if err != nil {
		return nil, nil, errBadRequest{err.Error()}
	}
	if installed != "" && contract.Valid(installed) && contract.Valid(version) && contract.Compare(version, installed) < 0 {
		return nil, nil, errConflict{fmt.Sprintf(
			"%s %s is installed; %s is older and the hub does not downgrade — use helm directly", t.Name, installed, version)}
	}
	opts.Version = version
	ch, err := i.loadChart(opts, t.ChartRef)
	if err != nil {
		return nil, nil, err
	}
	var annotations map[string]string
	if ch.Metadata != nil {
		annotations = ch.Metadata.Annotations
	}
	vals, err := admitChart(t, version, annotations, check, req.AcknowledgeIncompatible)
	if err != nil {
		return nil, nil, err
	}
	return ch, vals, nil
}

func (i *installer) install(ctx context.Context, t installTarget, req actionRequest) (releaseInfo, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	cfg, err := i.actionConfig(t.Namespace)
	if err != nil {
		return releaseInfo{}, err
	}
	replace, err := replaceableRelease(cfg, t)
	if err != nil {
		return releaseInfo{}, err
	}

	inst := newInstallAction(cfg, t, replace)
	inst.SetRegistryClient(i.registry)
	ch, vals, err := i.prepareChart(ctx, &inst.ChartPathOptions, t, req, "")
	if err != nil {
		return releaseInfo{}, err
	}
	rel, err := inst.RunWithContext(ctx, ch, i.installValues(t, vals))
	if err != nil {
		return releaseInfo{}, err
	}
	return toReleaseInfo(rel), nil
}

func newInstallAction(cfg *action.Configuration, t installTarget, replace bool) *action.Install {
	inst := action.NewInstall(cfg)
	inst.ReleaseName = t.Release
	inst.Namespace = t.Namespace
	inst.CreateNamespace = true
	inst.Replace = replace
	inst.Timeout = helmOperationTimeout
	return inst
}

// replaceableRelease reports whether installing t must replace an existing
// release, which is the case when its first install failed. Helm refuses to
// install over such a release and cannot upgrade it either ("has no deployed
// releases"), so without this a failed first install could only be retried
// after a manual helm uninstall. Any other existing release is a conflict.
func replaceableRelease(cfg *action.Configuration, t installTarget) (bool, error) {
	hist, err := cfg.Releases.History(t.Release)
	if errors.Is(err, driver.ErrReleaseNotFound) || (err == nil && len(hist) == 0) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read history of release %s/%s: %w", t.Namespace, t.Release, err)
	}
	var latest *release.Release
	for _, candidate := range hist {
		if latest == nil || candidate.Version > latest.Version {
			latest = candidate
		}
	}
	if err := releaseOwnsTarget(latest, t); err != nil {
		return false, err
	}
	if neverDeployed(hist) {
		return true, nil
	}
	return false, errConflict{fmt.Sprintf("release %s/%s already exists", t.Namespace, t.Release)}
}

func expectedChartName(t installTarget) string {
	if name := chartName(t.ChartRef); name != "" {
		return name
	}
	return t.Release
}

func releaseOwnsTarget(rel *release.Release, target installTarget) error {
	expected := expectedChartName(target)
	actual := ""
	if rel != nil && rel.Chart != nil && rel.Chart.Metadata != nil {
		actual = rel.Chart.Metadata.Name
	}
	if expected == "" || actual == expected {
		return nil
	}
	return errConflict{fmt.Sprintf(
		"release %s/%s contains chart %q, not expected chart %q; manage it with helm directly",
		target.Namespace, target.Release, valueOrUnknown(actual), expected,
	)}
}

func valueOrUnknown(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}

// neverDeployed reports whether the latest revision of a release failed and no
// revision was ever deployed (a superseded revision was deployed once).
func neverDeployed(hist []*release.Release) bool {
	var latest *release.Release
	for _, r := range hist {
		if r.Info == nil {
			continue
		}
		if r.Info.Status == release.StatusDeployed || r.Info.Status == release.StatusSuperseded {
			return false
		}
		if latest == nil || r.Version > latest.Version {
			latest = r
		}
	}
	return latest != nil && latest.Info.Status == release.StatusFailed
}

func (i *installer) upgrade(ctx context.Context, t installTarget, req actionRequest) (releaseInfo, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.upgradeLocked(ctx, t, req)
}

// upgradeLocked upgrades t's release to a release of its catalog channel. The
// caller holds i.mu.
func (i *installer) upgradeLocked(ctx context.Context, t installTarget, req actionRequest) (releaseInfo, error) {
	cfg, err := i.actionConfig(t.Namespace)
	if err != nil {
		return releaseInfo{}, err
	}
	current, err := action.NewGet(cfg).Run(t.Release)
	if err != nil {
		return releaseInfo{}, errConflict{fmt.Sprintf(
			"release %s/%s not found; it may have been installed under a different name — upgrade it with helm directly",
			t.Namespace, t.Release)}
	}
	if err := releaseOwnsTarget(current, t); err != nil {
		return releaseInfo{}, err
	}
	if hist, err := cfg.Releases.History(t.Release); err == nil && neverDeployed(hist) {
		return releaseInfo{}, errConflict{fmt.Sprintf(
			"the first install of release %s/%s failed, so there is nothing to upgrade; install it again", t.Namespace, t.Release)}
	}

	up := action.NewUpgrade(cfg)
	up.Namespace = t.Namespace
	up.Timeout = helmOperationTimeout
	// Keep the admin's custom values, but pick up new chart defaults.
	up.ResetThenReuseValues = true
	up.SetRegistryClient(i.registry)

	ch, vals, err := i.prepareChart(ctx, &up.ChartPathOptions, t, req, toReleaseInfo(current).ChartVersion)
	if err != nil {
		return releaseInfo{}, err
	}
	rel, err := up.RunWithContext(ctx, t.Release, ch, i.withCoreValues(t, vals))
	if err != nil {
		return releaseInfo{}, err
	}
	return toReleaseInfo(rel), nil
}

// installValues are the values a first install of t runs with: vals, where
// core is, and the catalog's defaults. The catalog's defaults apply only on
// install: an upgrade reuses the release's values, which an admin may have
// changed since.
func (i *installer) installValues(t installTarget, vals map[string]any) map[string]any {
	return chartutil.CoalesceTables(i.withCoreValues(t, vals), t.DefaultValues)
}

// withCoreValues adds where core is, openeverest.url and
// openeverest.namespace (the extension contract), to the values vals passes to
// Helm, so the extension finds core without a default of its own. They win
// over the catalog's defaults, which cannot know the cluster, and, on
// upgrade, over the release's stored values: the hub owns these two keys on
// the releases it manages, and refreshes them on every upgrade in case core
// moved. Every other stored value is kept. plugin-hub's own release gets
// nothing: it is configured where it is deployed.
func (i *installer) withCoreValues(t installTarget, vals map[string]any) map[string]any {
	if i.isSelf(t) {
		return vals
	}
	core := map[string]any{}
	if url := openeverestURL(); url != "" {
		core["url"] = url
	}
	if ns := coreNamespace(); ns != "" {
		core["namespace"] = ns
	}
	if len(core) == 0 {
		return vals
	}
	out := map[string]any{}
	for k, v := range vals {
		out[k] = v
	}
	if existing, ok := out["openeverest"].(map[string]any); ok {
		merged := map[string]any{}
		for k, v := range existing {
			merged[k] = v
		}
		for k, v := range core {
			merged[k] = v
		}
		core = merged
	}
	out["openeverest"] = core
	return out
}

// uninstallConfirmPhrase must be sent to uninstall a provider that still has
// instances. Enforced server-side so the warning can't be bypassed via API.
const uninstallConfirmPhrase = "UNINSTALL"

type errInstancesInUse struct{ instances []string }

func (e errInstancesInUse) Error() string {
	return fmt.Sprintf("%d instance(s) use this provider; confirm with %q to uninstall anyway",
		len(e.instances), uninstallConfirmPhrase)
}

func (i *installer) uninstall(_ context.Context, t installTarget, confirm string) (releaseInfo, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	if t.ProviderName != "" && confirm != uninstallConfirmPhrase {
		instances, err := i.instancesUsing(t.ProviderName)
		if err != nil {
			return releaseInfo{}, fmt.Errorf("could not check instances using this provider: %w", err)
		}
		if len(instances) > 0 {
			return releaseInfo{}, errInstancesInUse{instances}
		}
	}

	cfg, err := i.actionConfig(t.Namespace)
	if err != nil {
		return releaseInfo{}, err
	}
	current, err := action.NewGet(cfg).Run(t.Release)
	if err != nil {
		return releaseInfo{}, errConflict{fmt.Sprintf(
			"release %s/%s not found; it may have been installed under a different name — uninstall it with helm directly",
			t.Namespace, t.Release)}
	}
	if err := releaseOwnsTarget(current, t); err != nil {
		return releaseInfo{}, err
	}
	un := action.NewUninstall(cfg)
	un.Timeout = helmOperationTimeout
	res, err := un.Run(t.Release)
	if err != nil {
		return releaseInfo{}, err
	}
	info := releaseInfo{Release: t.Release, Namespace: t.Namespace, Status: "uninstalled"}
	if res != nil && res.Release != nil {
		info = toReleaseInfo(res.Release)
	}
	return info, nil
}

var instanceGVR = oecorev1.GroupVersion.WithResource("instances")

// instancesUsing lists "<namespace>/<name>" of every Instance whose
// spec.providerRef.name is the provider, by its name or its pre-rename name
// (see providerNames): Instances of an old release still name the old one. It
// uses the plugin's own ServiceAccount, so the result covers namespaces the
// requesting admin may not see in OpenEverest.
func (i *installer) instancesUsing(providerName string) ([]string, error) {
	names := providerNames(providerName)
	client, err := i.kubeClient()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), everestCallTimeout)
	defer cancel()
	list, err := client.Resource(instanceGVR).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, item := range list.Items {
		ref, _, _ := unstructured.NestedString(item.Object, "spec", "providerRef", "name")
		if slices.Contains(names, ref) {
			out = append(out, item.GetNamespace()+"/"+item.GetName())
		}
	}
	sort.Strings(out)
	return out, nil
}

func clusterDynamicClient() (dynamic.Interface, error) {
	restCfg, err := genericclioptions.NewConfigFlags(false).ToRESTConfig()
	if err != nil {
		return nil, err
	}
	return dynamic.NewForConfig(restCfg)
}

func (i *installer) kubeClient() (dynamic.Interface, error) {
	if i.dynamicClient != nil {
		return i.dynamicClient()
	}
	return clusterDynamicClient()
}

// releasesFor reports the Helm release backing each catalog entry, keyed by
// "<type>:<name>". It gives the UI the real chart version (the Plugin CR and
// provider labels carry the app version, which can differ) and in-flight or
// failed statuses that core does not expose.
//
// It reads the releases of the namespaces the installer works in (see
// releaseNamespaces). A namespace whose releases can't be read is reported
// in the error, and the entries of the other namespaces are still matched.
func (i *installer) releasesFor(index extensionIndex) (map[string]releaseInfo, error) {
	var (
		configs = map[string]*action.Configuration{}
		rels    []*release.Release
		errs    []error
	)
	for _, namespace := range i.releaseNamespaces(index) {
		cfg, listed, err := i.listReleases(namespace)
		if err != nil {
			if namespace != "" {
				err = fmt.Errorf("namespace %s: %w", namespace, err)
			}
			errs = append(errs, err)
			continue
		}
		configs[namespace] = cfg
		rels = append(rels, listed...)
	}
	return i.matchReleases(configs, rels, index), errors.Join(errs...)
}

// releaseNamespaces lists, each once, the namespaces whose releases back
// catalog entries: each entry's target namespace, where install, upgrade and
// uninstall run (the catalog's install.helm.namespace, else the namespace
// core runs in, "" when that is unknown), and for plugin-hub's own entry the
// namespace of the release that runs this pod.
func (i *installer) releaseNamespaces(index extensionIndex) []string {
	var (
		out  []string
		seen = map[string]bool{}
	)
	add := func(namespace string) {
		if !seen[namespace] {
			seen[namespace] = true
			out = append(out, namespace)
		}
	}
	for _, ext := range index.Extensions {
		t, err := targetFromEntry(ext)
		if err != nil {
			continue
		}
		if i.isSelf(t) {
			if i.selfRelease != "" && i.selfNamespace != "" {
				add(i.selfNamespace)
			}
			continue
		}
		add(t.Namespace)
	}
	return out
}

// listReleases lists every release in namespace, in any state, and returns
// the Helm configuration that read them.
func (i *installer) listReleases(namespace string) (*action.Configuration, []*release.Release, error) {
	newConfig := i.releaseConfig
	if newConfig == nil {
		newConfig = i.actionConfig
	}
	cfg, err := newConfig(namespace)
	if err != nil {
		return nil, nil, err
	}
	list := action.NewList(cfg)
	list.StateMask = action.ListAll
	rels, err := list.Run()
	if err != nil {
		return nil, nil, err
	}
	return cfg, rels, nil
}

// matchReleases maps catalog entries to their releases in rels. plugin-hub's
// own entry maps to the release that runs this pod, whatever its name.
// configs holds, by namespace, the Helm configuration that read the
// releases, for their history.
func (i *installer) matchReleases(configs map[string]*action.Configuration, rels []*release.Release, index extensionIndex) map[string]releaseInfo {
	byKey := map[string]*release.Release{}
	for _, rel := range rels {
		byKey[rel.Namespace+"/"+rel.Name] = rel
	}
	out := map[string]releaseInfo{}
	for _, ext := range index.Extensions {
		t, err := targetFromEntry(ext)
		if err != nil {
			continue
		}
		if i.isSelf(t) {
			if rel, ok := byKey[i.selfNamespace+"/"+i.selfRelease]; ok {
				out[ext.Type+":"+ext.Name] = i.selfReleaseInfo(rel)
			}
			continue
		}
		if rel, ok := byKey[t.Namespace+"/"+t.Release]; ok {
			info := toReleaseInfo(rel)
			if err := releaseOwnsTarget(rel, t); err != nil {
				info.OwnershipConflict = err.Error()
				out[ext.Type+":"+ext.Name] = info
				continue
			}
			if cfg := configs[rel.Namespace]; cfg != nil && rel.Info != nil && rel.Info.Status == release.StatusFailed {
				info.FailedInstall = failedFirstInstall(cfg, rel)
			}
			out[ext.Type+":"+ext.Name] = info
		}
	}
	return out
}

func failedFirstInstall(cfg *action.Configuration, rel *release.Release) bool {
	hist, err := cfg.Releases.History(rel.Name)
	if err != nil {
		return false
	}
	var own []*release.Release
	for _, r := range hist {
		if r.Namespace == rel.Namespace {
			own = append(own, r)
		}
	}
	return neverDeployed(own)
}

type errConflict struct{ msg string }

func (e errConflict) Error() string { return e.msg }

type errBadRequest struct{ msg string }

func (e errBadRequest) Error() string { return e.msg }

// ---------------------------------------------------------------------------
// HTTP handlers
// ---------------------------------------------------------------------------

type installerStatus struct {
	Enabled    bool                   `json:"enabled"`
	CanInstall bool                   `json:"canInstall"`
	Releases   map[string]releaseInfo `json:"releases,omitempty"`
	// Self is the "<type>:<name>" key of plugin-hub's own catalog entry, which
	// the installer refuses to modify; the UI hides one-click actions for it.
	Self string `json:"self,omitempty"`
	// SelfUpdate says how plugin-hub itself can be updated.
	SelfUpdate *selfUpdateStatus `json:"selfUpdate,omitempty"`
	// OpenEverest is where the hub finds core, which it passes to the charts
	// it installs. The UI puts it in the Helm commands it shows, for everyone.
	OpenEverest coreLocation `json:"openeverest"`
	Error       string       `json:"error,omitempty"`
}

// coreLocation is where core is, as the extension contract's openeverest.*
// values name it. Empty fields are unknown.
type coreLocation struct {
	URL       string `json:"url,omitempty"`
	Namespace string `json:"namespace,omitempty"`
}

func makeInstallerStatusHandler(inst *installer, cache *catalogCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status := installerStatus{
			Enabled:     inst.enabled,
			OpenEverest: coreLocation{URL: openeverestURL(), Namespace: coreNamespace()},
		}
		if !inst.enabled {
			writeJSON(w, http.StatusOK, status)
			return
		}
		caller, err := resolveCaller(resolveAuthHeader(r))
		if err != nil {
			status.Error = "could not verify permissions: " + err.Error()
			writeJSON(w, http.StatusOK, status)
			return
		}
		status.CanInstall = caller.canAdmin
		if !caller.canAdmin {
			writeJSON(w, http.StatusOK, status)
			return
		}
		index, err := loadIndex(cache)
		if err != nil {
			status.Error = err.Error()
			writeJSON(w, http.StatusOK, status)
			return
		}
		releases, err := inst.releasesFor(index)
		if err != nil {
			status.Error = "could not list Helm releases: " + err.Error()
		}
		status.Releases = releases
		status.Self = inst.selfKey(index)
		status.SelfUpdate = inst.selfUpdateStatus(r.Context(), index)
		writeJSON(w, http.StatusOK, status)
	}
}

type actionRequest struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Confirm string `json:"confirm,omitempty"`
	// Version picks a release of the catalog channel; by default the newest
	// one that works with the cluster.
	Version string `json:"version,omitempty"`
	// AcknowledgeIncompatible installs a release that does not work with
	// the cluster anyway.
	AcknowledgeIncompatible bool `json:"acknowledgeIncompatible,omitempty"`
}

type helmOperation func(ctx context.Context, t installTarget, req actionRequest) (releaseInfo, error)

func registerInstallerRoutes(mux *http.ServeMux, inst *installer, cache *catalogCache) {
	mux.HandleFunc("GET /api/installer", makeInstallerStatusHandler(inst, cache))
	mux.HandleFunc("GET /api/uninstall/preflight", makeUninstallPreflightHandler(inst, cache))
	mux.HandleFunc("POST /api/install", makeInstallerActionHandler(inst, cache, "install",
		func(ctx context.Context, t installTarget, req actionRequest) (releaseInfo, error) {
			return inst.install(ctx, t, req)
		}))
	mux.HandleFunc("POST /api/upgrade", makeInstallerActionHandler(inst, cache, "upgrade",
		func(ctx context.Context, t installTarget, req actionRequest) (releaseInfo, error) {
			return inst.upgrade(ctx, t, req)
		}))
	mux.HandleFunc("POST /api/uninstall", makeInstallerActionHandler(inst, cache, "uninstall",
		func(ctx context.Context, t installTarget, req actionRequest) (releaseInfo, error) {
			return inst.uninstall(ctx, t, req.Confirm)
		}))
	mux.HandleFunc("POST /api/self-update", makeSelfUpdateHandler(inst, cache))
}

// authorizeTarget applies both installer gates and resolves the catalog
// entry. On failure it has already written the HTTP error and returns false.
func authorizeTarget(w http.ResponseWriter, r *http.Request, inst *installer, cache *catalogCache,
	verb, extType, name string) (installTarget, callerIdentity, bool) {
	caller, index, ok := authorizeAdmin(w, r, inst, cache, verb+" extensions")
	if !ok {
		return installTarget{}, callerIdentity{}, false
	}
	target, err := resolveTarget(index, extType, name)
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return installTarget{}, callerIdentity{}, false
	}
	if inst.isSelf(target) {
		apiError(w, http.StatusBadRequest, "plugin-hub cannot "+verb+" itself; use helm directly")
		return installTarget{}, callerIdentity{}, false
	}
	return target, caller, true
}

// authorizeAdmin applies both installer gates and loads the catalog. On
// failure it has already written the HTTP error and returns false.
func authorizeAdmin(w http.ResponseWriter, r *http.Request, inst *installer, cache *catalogCache,
	what string) (callerIdentity, extensionIndex, bool) {
	if !inst.enabled {
		apiError(w, http.StatusForbidden, "installer is disabled; enable it with --set installer.enabled=true")
		return callerIdentity{}, extensionIndex{}, false
	}
	caller, err := resolveCaller(resolveAuthHeader(r))
	if err != nil {
		apiError(w, http.StatusBadGateway, "could not verify permissions: "+err.Error())
		return callerIdentity{}, extensionIndex{}, false
	}
	if !caller.canAdmin {
		apiError(w, http.StatusForbidden, "only administrators can "+what)
		return callerIdentity{}, extensionIndex{}, false
	}
	index, err := loadIndex(cache)
	if err != nil {
		apiError(w, http.StatusBadGateway, err.Error())
		return callerIdentity{}, extensionIndex{}, false
	}
	return caller, index, true
}

type uninstallPreflight struct {
	Release   string   `json:"release"`
	Namespace string   `json:"namespace"`
	Instances []string `json:"instances"`
}

func makeUninstallPreflightHandler(inst *installer, cache *catalogCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		target, _, ok := authorizeTarget(w, r, inst, cache, "uninstall", q.Get("type"), q.Get("name"))
		if !ok {
			return
		}
		out := uninstallPreflight{Release: target.Release, Namespace: target.Namespace, Instances: []string{}}
		if target.ProviderName != "" {
			instances, err := inst.instancesUsing(target.ProviderName)
			if err != nil {
				apiError(w, http.StatusBadGateway, "could not check instances using this provider: "+err.Error())
				return
			}
			if instances != nil {
				out.Instances = instances
			}
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func makeInstallerActionHandler(inst *installer, cache *catalogCache, verb string, op helmOperation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req actionRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, maxActionBodyBytes)).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		target, caller, ok := authorizeTarget(w, r, inst, cache, verb, req.Type, req.Name)
		if !ok {
			return
		}

		requested := req.Version
		if requested == "" {
			requested = "newest compatible"
		}
		log.Printf("installer: %s requested %s of %s %q (%s@%s → %s/%s, acknowledge incompatible: %t)",
			caller.subject, verb, target.Type, target.Name, target.ChartRef, requested, target.Namespace, target.Release,
			req.AcknowledgeIncompatible)

		ctx, cancel := context.WithTimeout(r.Context(), helmOperationTimeout)
		defer cancel()
		info, err := op(ctx, target, req)
		if err != nil {
			log.Printf("installer: %s of %s %q failed: %v", verb, target.Type, target.Name, err)
			writeOperationError(w, verb, err)
			return
		}
		log.Printf("installer: %s of %s %q succeeded (status %s)", verb, target.Type, target.Name, info.Status)
		writeJSON(w, http.StatusOK, info)
	}
}

// writeOperationError maps the error of a Helm operation to its HTTP response.
func writeOperationError(w http.ResponseWriter, verb string, err error) {
	var inUse errInstancesInUse
	if errors.As(err, &inUse) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "instances": inUse.instances})
		return
	}
	var conflict errConflict
	if errors.As(err, &conflict) {
		apiError(w, http.StatusConflict, err.Error())
		return
	}
	var incompatible errIncompatible
	if errors.As(err, &incompatible) {
		writeJSON(w, http.StatusConflict, incompatible.body())
		return
	}
	var badRequest errBadRequest
	if errors.As(err, &badRequest) {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	apiError(w, http.StatusInternalServerError, verb+" failed: "+err.Error())
}

func loadIndex(cache *catalogCache) (extensionIndex, error) {
	body, _, err := cache.get()
	if err != nil {
		return extensionIndex{}, fmt.Errorf("failed to fetch hub index: %w", err)
	}
	var index extensionIndex
	if err := json.Unmarshal(body, &index); err != nil {
		return extensionIndex{}, fmt.Errorf("failed to parse hub index: %w", err)
	}
	return index, nil
}
