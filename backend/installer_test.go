package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openeverest/openeverest/api/v2/contract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/cli"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestEvaluatePermissions(t *testing.T) {
	tests := []struct {
		name        string
		rbacEnabled bool
		perms       [][]string
		want        bool
	}{
		{name: "rbac disabled allows any authenticated user", rbacEnabled: false, want: true},
		{
			name:        "admin role wildcard action",
			rbacEnabled: true,
			perms:       [][]string{{"admin", "plugins", "*", "*/*"}},
			want:        true,
		},
		{
			name:        "explicit create on all plugins in this cluster",
			rbacEnabled: true,
			perms:       [][]string{{"alice", "plugins", "create", "main/*"}},
			want:        true,
		},
		{
			name:        "create scoped to one named plugin is not enough",
			rbacEnabled: true,
			perms:       [][]string{{"alice", "plugins", "create", "main/plugin-metrics"}},
			want:        false,
		},
		{
			name:        "create on another cluster is not enough",
			rbacEnabled: true,
			perms:       [][]string{{"alice", "plugins", "create", "other/*"}},
			want:        false,
		},
		{
			name:        "read-only plugins access",
			rbacEnabled: true,
			perms:       [][]string{{"bob", "plugins", "read", "*/*"}},
			want:        false,
		},
		{
			name:        "unrelated resource wildcard",
			rbacEnabled: true,
			perms:       [][]string{{"bob", "instances", "*", "*/*/*"}},
			want:        false,
		},
		{name: "no permissions", rbacEnabled: true, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := evaluatePermissions(tt.rbacEnabled, tt.perms, "main")
			if got.canAdmin != tt.want {
				t.Fatalf("canAdmin = %v, want %v", got.canAdmin, tt.want)
			}
		})
	}
}

// fakeCore serves the self-access review and permissions endpoints of core,
// answering 404 for a nil handler, and points the backend at it.
func fakeCore(t *testing.T, review, permissions http.HandlerFunc) {
	t.Helper()
	mux := http.NewServeMux()
	if review != nil {
		mux.HandleFunc("POST /v1/self-access-reviews", review)
	}
	if permissions != nil {
		mux.HandleFunc("GET /v1/permissions", permissions)
	}
	core := httptest.NewServer(mux)
	t.Cleanup(core.Close)
	t.Setenv("OPENEVEREST_URL", core.URL)
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func reviewScope(scope string) string {
	return `{"items": [{"id": "install", "scope": "` + scope + `"}], "revision": "r1"}`
}

func reviewError(reason, field string) string {
	return `{"items": [{"id": "install", "decision": "error", "error": {"reason": "` + reason +
		`", "message": "unknown operation \"createPlugin\"", "field": "` + field + `"}}]}`
}

// testJWT is an unsigned JWT carrying sub, enough for the subject decoding.
func testJWT(sub string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(`{"sub":"`+sub+`","exp":1}`)) + ".sig"
}

func TestResolveCaller(t *testing.T) {
	const (
		rbacDisabled = `{"enabled": false, "permissions": []}`
		adminTuples  = `{"enabled": true, "permissions": [["bob", "plugins", "*", "*/*"]]}`
		readTuples   = `{"enabled": true, "permissions": [["bob", "plugins", "read", "*/*"]]}`
	)
	tests := []struct {
		name        string
		review      http.HandlerFunc
		permissions http.HandlerFunc
		want        bool
		wantErr     string
	}{
		{name: "scope all is admin", review: reply(http.StatusOK, reviewScope("all")), want: true},
		{name: "scope some is not admin", review: reply(http.StatusOK, reviewScope("some"))},
		{name: "scope none is not admin", review: reply(http.StatusOK, reviewScope("none"))},
		{
			name:   "denied is not admin",
			review: reply(http.StatusOK, `{"items": [{"id": "install", "decision": "denied"}]}`),
		},
		{
			name:        "NotImplemented operation falls back to permissions, RBAC disabled",
			review:      reply(http.StatusOK, reviewError("NotImplemented", "operation")),
			permissions: reply(http.StatusOK, rbacDisabled),
			want:        true,
		},
		{
			name:        "InvalidRequest operation falls back to permissions, admin tuple",
			review:      reply(http.StatusOK, reviewError("InvalidRequest", "operation")),
			permissions: reply(http.StatusOK, adminTuples),
			want:        true,
		},
		{
			name:        "fallback to permissions without a cluster-wide grant",
			review:      reply(http.StatusOK, reviewError("NotImplemented", "operation")),
			permissions: reply(http.StatusOK, readTuples),
		},
		{
			name:        "review endpoint missing falls back to permissions",
			permissions: reply(http.StatusOK, rbacDisabled),
			want:        true,
		},
		{name: "core answers neither", wantErr: "supports neither"},
		{name: "review unauthorized", review: reply(http.StatusUnauthorized, `{}`)},
		{name: "review forbidden", review: reply(http.StatusForbidden, `{}`)},
		{
			name:        "fallback unauthorized",
			permissions: reply(http.StatusUnauthorized, `{}`),
		},
		{
			name:    "other error answers are failures",
			review:  reply(http.StatusOK, reviewError("NotImplemented", "params.name")),
			wantErr: "could not answer (NotImplemented)",
		},
		{
			name:    "unavailable is a failure",
			review:  reply(http.StatusOK, reviewError("Unavailable", "")),
			wantErr: "could not answer (Unavailable)",
		},
		{
			name: "rate limited",
			review: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(http.StatusTooManyRequests)
			},
			wantErr: "retry after 3 seconds",
		},
		{name: "server error", review: reply(http.StatusInternalServerError, `{}`), wantErr: "status 500"},
		{
			name:    "item not answered",
			review:  reply(http.StatusOK, `{"items": []}`),
			wantErr: "did not answer",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeCore(t, tt.review, tt.permissions)
			got, err := resolveCaller("Bearer " + testJWT("alice"))
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.False(t, got.canAdmin)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.canAdmin)
		})
	}
}

func TestResolveCallerAsksCreatePluginScope(t *testing.T) {
	t.Setenv("OPENEVEREST_CLUSTER_NAME", "prod")
	var got struct {
		auth string
		body map[string]any
	}
	fakeCore(t, func(w http.ResponseWriter, r *http.Request) {
		got.auth = r.Header.Get("Authorization")
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&got.body))
		reply(http.StatusOK, reviewScope("all"))(w, r)
	}, func(http.ResponseWriter, *http.Request) {
		t.Error("permissions must not be read when the review answers")
	})

	token := testJWT("alice")
	caller, err := resolveCaller("Bearer " + token)
	require.NoError(t, err)
	assert.Equal(t, callerIdentity{subject: "alice", canAdmin: true}, caller)
	assert.Equal(t, "Bearer "+token, got.auth)
	// No name: the item asks about every plugin in the cluster.
	assert.Equal(t, map[string]any{"items": []any{map[string]any{
		"id": "install", "operation": "createPlugin", "params": map[string]any{"cluster": "prod"},
	}}}, got.body)
}

func TestResolveCallerSubject(t *testing.T) {
	legacy := reply(http.StatusOK, `{"enabled": true, "permissions": [["bob", "plugins", "*", "*/*"]]}`)

	fakeCore(t, nil, legacy)
	caller, err := resolveCaller("Bearer " + testJWT("alice"))
	require.NoError(t, err)
	assert.Equal(t, "alice", caller.subject, "the token's subject wins")

	caller, err = resolveCaller("Bearer opaque-token")
	require.NoError(t, err)
	assert.Equal(t, "bob", caller.subject, "the legacy permissions name the subject")

	fakeCore(t, reply(http.StatusOK, reviewScope("all")), nil)
	caller, err = resolveCaller("Bearer opaque-token")
	require.NoError(t, err)
	assert.Equal(t, "unknown", caller.subject)

	caller, err = resolveCaller("")
	require.NoError(t, err)
	assert.Equal(t, callerIdentity{}, caller, "no credential, no call to core")
}

func TestTokenSubject(t *testing.T) {
	for header, want := range map[string]string{
		"Bearer " + testJWT("admin"):        "admin",
		"Bearer " + testJWT("") + "":        "",
		"Basic " + testJWT("admin"):         "",
		"Bearer not-a-jwt":                  "",
		"Bearer a.%%%.c":                    "",
		"Bearer " + strings.Repeat("x.", 2): "",
	} {
		assert.Equal(t, want, tokenSubject(header), header)
	}
}

func TestResolveTarget(t *testing.T) {
	index := extensionIndex{Extensions: []extensionSummary{
		{
			Name: "plugin-metrics",
			Type: "plugin",
			Artifacts: map[string]any{"chart": map[string]any{
				"defaultChannel": "stable",
				"channels": map[string]any{"stable": map[string]any{
					"ref": "oci://ghcr.io/openeverest/charts/plugin-metrics", "version": "0.2.2",
				}},
			}},
			Install: map[string]any{"helm": map[string]any{"releaseName": "metrics", "namespace": "monitoring"}},
		},
		{Name: "mssql", Type: "provider", Access: "gated"},
	}}

	got, err := resolveTarget(index, "plugin", "plugin-metrics")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := installTarget{
		Type: "plugin", Name: "plugin-metrics",
		ChartRef: "oci://ghcr.io/openeverest/charts/plugin-metrics", Version: "0.2.2",
		Releases: []catalogRelease{{Version: "0.2.2", stampUnknown: true}},
		Release:  "metrics", Namespace: "monitoring",
		RootObjectNames: []string{"plugin-metrics"},
	}
	assert.Equal(t, want, got)

	if _, err := resolveTarget(index, "provider", "plugin-metrics"); err == nil {
		t.Fatal("type mismatch must not resolve")
	}
	if _, err := resolveTarget(index, "provider", "mssql"); err == nil {
		t.Fatal("gated entry must not resolve")
	}
}

func TestTargetNamespace(t *testing.T) {
	entry := func(install map[string]any) extensionSummary {
		ext := chartEntry("demo", "provider", map[string]any{"ref": "oci://example/demo", "version": "1.0.0"})
		ext.Install = install
		return ext
	}
	tests := []struct {
		name                    string
		install                 map[string]any
		namespace, podNamespace string
		want                    string
	}{
		{
			name:    "the catalog's namespace is honoured",
			install: map[string]any{"helm": map[string]any{"namespace": "monitoring"}}, podNamespace: "openopeneverest-system",
			want: "monitoring",
		},
		{name: "core's namespace", namespace: "openeverest-system", podNamespace: "tools", want: "openeverest-system"},
		{name: "plugin-hub's namespace, which is core's", podNamespace: "openopeneverest-system", want: "openopeneverest-system"},
		{name: "unknown", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setCoreEnv(t, "", tt.namespace, tt.podNamespace)
			got, err := targetFromEntry(entry(tt.install))
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Namespace)
		})
	}
}

func TestActionConfigNeedsANamespace(t *testing.T) {
	_, err := (&installer{}).actionConfig("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openeverest.namespace")
}

func TestTargetProviderName(t *testing.T) {
	chartArtifacts := map[string]any{"chart": map[string]any{
		"defaultChannel": "stable",
		"channels":       map[string]any{"stable": map[string]any{"ref": "oci://example/chart", "version": "1.0.0"}},
	}}
	tests := []struct {
		name string
		ext  extensionSummary
		want string
	}{
		{
			name: "provider uses providerName when set",
			ext: extensionSummary{Name: "percona-postgresql", Type: "provider", Artifacts: chartArtifacts,
				Provider: map[string]any{"providerName": "provider-percona-postgresql"}},
			want: "provider-percona-postgresql",
		},
		{
			name: "provider falls back to catalog name",
			ext:  extensionSummary{Name: "valkey", Type: "provider", Artifacts: chartArtifacts},
			want: "valkey",
		},
		{
			name: "plugins have no provider name",
			ext:  extensionSummary{Name: "plugin-metrics", Type: "plugin", Artifacts: chartArtifacts},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := targetFromEntry(tt.ext)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.ProviderName != tt.want {
				t.Fatalf("ProviderName = %q, want %q", got.ProviderName, tt.want)
			}
		})
	}
}

func TestResolveTargetReadsCatalogReleases(t *testing.T) {
	index := extensionIndex{Extensions: []extensionSummary{chartEntry("psmdb", "provider", map[string]any{
		"ref": "oci://example/psmdb", "version": "0.8.0", "head": "0.8.0",
		"releases": []any{indexRelease("0.8.0", "2.2.0"), indexRelease("0.7.0", "")},
	})}}
	got, err := resolveTarget(index, "provider", "psmdb")
	require.NoError(t, err)
	assert.Equal(t, "0.8.0", got.Version)
	assert.Equal(t, []catalogRelease{
		{Version: "0.8.0", Digest: "sha256:0.8.0", ContractVersion: "2.2.0"},
		{Version: "0.7.0", Digest: "sha256:0.7.0"},
	}, got.Releases)
}

func revision(version int, status release.Status) *release.Release {
	return &release.Release{
		Name: "demo", Namespace: "openeverest-system", Version: version,
		Info:  &release.Info{Status: status},
		Chart: demoChart("0.6.0"),
	}
}

func TestNeverDeployed(t *testing.T) {
	tests := []struct {
		name string
		hist []*release.Release
		want bool
	}{
		{"failed first install", []*release.Release{revision(1, release.StatusFailed)}, true},
		{"failed retry of a failed install", []*release.Release{
			revision(1, release.StatusFailed), revision(2, release.StatusFailed),
		}, true},
		{"deployed", []*release.Release{revision(1, release.StatusDeployed)}, false},
		{"failed upgrade of a deployed release", []*release.Release{
			revision(1, release.StatusSuperseded), revision(2, release.StatusFailed),
		}, false},
		{"install in progress", []*release.Release{revision(1, release.StatusPendingInstall)}, false},
		{"no history", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, neverDeployed(tt.hist))
		})
	}
}

func demoChart(version string) *chart.Chart {
	return &chart.Chart{
		Metadata: &chart.Metadata{APIVersion: chart.APIVersionV2, Name: "demo", Version: version},
		Templates: []*chart.File{{
			Name: "templates/configmap.yaml",
			Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: demo\n"),
		}},
	}
}

func memoryConfig(t *testing.T) *action.Configuration {
	t.Helper()
	return &action.Configuration{
		Releases:     storage.Init(driver.NewMemory()),
		KubeClient:   &kubefake.PrintingKubeClient{Out: io.Discard},
		Capabilities: chartutil.DefaultCapabilities,
		Log:          func(string, ...any) {},
	}
}

func TestResolveTargetReadsDefaultValues(t *testing.T) {
	got, err := targetFromEntry(extensionSummary{
		Name: "demo", Type: "plugin",
		Artifacts: map[string]any{"chart": map[string]any{
			"defaultChannel": "stable",
			"channels": map[string]any{"stable": map[string]any{
				"ref": "oci://example.test/charts/demo", "version": "0.1.0",
			}},
		}},
		Install: map[string]any{"helm": map[string]any{"defaultValues": map[string]any{
			"openeverest":   map[string]any{"enabled": true},
			"image.tag":     "1,2",
			"image.enabled": "true",
		}}},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"openeverest": map[string]any{"enabled": true},
		"image":       map[string]any{"tag": "1,2", "enabled": true},
	}, got.DefaultValues)
}

func TestFailedFirstInstallCanBeRetried(t *testing.T) {
	cfg := memoryConfig(t)
	target := installTarget{
		Name: "demo", Release: "demo", Namespace: "openeverest-system",
		ChartRef: "oci://example.test/charts/demo",
	}

	replace, err := replaceableRelease(cfg, target)
	require.NoError(t, err)
	assert.False(t, replace, "nothing to replace before the first install")

	require.NoError(t, cfg.Releases.Create(revision(1, release.StatusFailed)))
	_, err = newInstallAction(cfg, target, false).RunWithContext(context.Background(), demoChart("0.7.0"), nil)
	require.Error(t, err, "Helm alone refuses to install over a failed release")

	replace, err = replaceableRelease(cfg, target)
	require.NoError(t, err)
	require.True(t, replace)
	rel, err := newInstallAction(cfg, target, replace).RunWithContext(context.Background(), demoChart("0.7.0"), nil)
	require.NoError(t, err)
	assert.Equal(t, 2, rel.Version)
	assert.Equal(t, release.StatusDeployed, rel.Info.Status)
	assert.False(t, failedFirstInstall(cfg, revision(1, release.StatusFailed)),
		"once a revision is deployed the release is no longer a failed install")

	_, err = replaceableRelease(cfg, target)
	var conflict errConflict
	require.ErrorAs(t, err, &conflict, "a deployed release is not replaced")
}

func TestFailedFirstInstallDoesNotReplaceUnrelatedChart(t *testing.T) {
	cfg := memoryConfig(t)
	rel := revision(1, release.StatusFailed)
	rel.Chart.Metadata.Name = "someone-elses-chart"
	require.NoError(t, cfg.Releases.Create(rel))

	replace, err := replaceableRelease(cfg, installTarget{
		Name: "demo", Release: "demo", Namespace: "openeverest-system",
		ChartRef: "oci://example.test/charts/demo",
	})
	assert.False(t, replace)
	var conflict errConflict
	require.ErrorAs(t, err, &conflict)
	assert.Contains(t, err.Error(), "someone-elses-chart")
	assert.Contains(t, err.Error(), "manage it with helm directly")
}

func TestFailedFirstInstallIgnoresOtherNamespaces(t *testing.T) {
	mem := driver.NewMemory()
	cfg := memoryConfig(t)
	cfg.Releases = storage.Init(mem)
	require.NoError(t, cfg.Releases.Create(revision(1, release.StatusFailed)))
	other := revision(1, release.StatusDeployed)
	other.Namespace = "elsewhere"
	require.NoError(t, cfg.Releases.Create(other))
	// A configuration that reads every namespace.
	mem.SetNamespace("")

	assert.True(t, failedFirstInstall(cfg, revision(1, release.StatusFailed)))
}

func TestAcknowledgeValues(t *testing.T) {
	assert.Equal(t, map[string]any{
		"compatibility": map[string]any{"acknowledge": map[string]any{"coreVersion": "2.1.0"}},
	}, acknowledgeValues("2.1.0"))
}

func TestInstallerActionHandler(t *testing.T) {
	fakeCore(t, reply(http.StatusOK, reviewScope("all")), nil)
	index, err := json.Marshal(testIndex())
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(index)
	}))
	defer hub.Close()
	cache := newCatalogCache(hub.URL, time.Minute)

	call := func(opErr error) (*httptest.ResponseRecorder, actionRequest) {
		var got actionRequest
		op := func(_ context.Context, _ installTarget, req actionRequest) (releaseInfo, error) {
			got = req
			return releaseInfo{Release: "psmdb", Status: "deployed"}, opErr
		}
		body := `{"type": "provider", "name": "percona-server-mongodb", "version": "0.8.0", "acknowledgeIncompatible": true}`
		req := httptest.NewRequest(http.MethodPost, "/api/install", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer token")
		rec := httptest.NewRecorder()
		makeInstallerActionHandler(&installer{enabled: true}, cache, "install", op)(rec, req)
		return rec, got
	}

	rec, req := call(nil)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "0.8.0", req.Version)
	assert.True(t, req.AcknowledgeIncompatible)

	rec, _ = call(errIncompatible{msg: "needs OpenEverest 2.2.0 or later", reason: "CoreTooOld", needs: "2.2.0", recommended: "0.7.0"})
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.JSONEq(t,
		`{"error": "needs OpenEverest 2.2.0 or later", "incompatible": true, "reason": "CoreTooOld", "needs": "2.2.0", "recommended": "0.7.0"}`,
		rec.Body.String())

	rec, _ = call(errBadRequest{"9.9.9 is not a release"})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

// Install now on Valkey 0.2.2, an unstamped release, on 2.0.0-rc.1 failed
// in Helm with a 500. The hub must refuse it before Helm runs, with a 409 the
// UI turns into "Install anyway", and still install it when acknowledged.
func TestInstallRefusesUnstampedRelease(t *testing.T) {
	fakeCore(t, reply(http.StatusOK, reviewScope("all")), nil)
	t.Setenv(openeverestNamespaceEnv, "openeverest-system")

	dir := t.TempDir()
	unstamped := demoChart("0.2.2")
	unstamped.Metadata.Name = "provider-valkey"
	require.NoError(t, chartutil.SaveDir(unstamped, dir))
	index, err := json.Marshal(extensionIndex{Extensions: []extensionSummary{
		chartEntry("valkey", "provider", map[string]any{
			"ref": filepath.Join(dir, "provider-valkey"), "version": "0.3.1", "head": "0.3.1",
			"releases": []any{indexRelease("0.3.1", "2.0.0-alpha.2"), indexRelease("0.2.2", "")},
		}),
	}})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(index)
	}))
	defer hub.Close()
	cache := newCatalogCache(hub.URL, time.Minute)

	cfg := memoryConfig(t)
	rc1 := func(name string) *metav1.PartialObjectMetadata {
		return crd(name, "2.0.0-rc.1", "2.0.0-rc.1", "2.0.0-rc.1")
	}
	inst := &installer{
		enabled:    true,
		settings:   cli.New(),
		crds:       func() (crdGetter, error) { return fakeCRDs(rc1(providersCRD), rc1(backupClassesCRD)), nil },
		helmConfig: func(string) (*action.Configuration, error) { return cfg, nil },
	}
	install := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/install", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer token")
		rec := httptest.NewRecorder()
		makeInstallerActionHandler(inst, cache, "install", inst.install)(rec, req)
		return rec
	}

	rec := install(`{"type": "provider", "name": "valkey", "version": "0.2.2"}`)
	assert.Equal(t, http.StatusConflict, rec.Code)
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, true, body["incompatible"])
	assert.Equal(t, contract.ReasonExtensionTooOld, body["reason"])
	assert.NotContains(t, body, "recommended", "no release of valkey works with this core")
	assert.Equal(t,
		"valkey 0.2.2 does not declare the OpenEverest it was built for, so it predates contract stamping and was "+
			"built for an older OpenEverest; update it to a release built for OpenEverest 2.0.0-rc.1 or later; this "+
			"cluster runs OpenEverest 2.0.0-rc.1. No release of valkey supports OpenEverest 2.0.0-rc.1 yet.",
		body["error"])
	_, err = cfg.Releases.History("valkey")
	require.ErrorIs(t, err, driver.ErrReleaseNotFound, "Helm never ran")

	rec = install(`{"type": "provider", "name": "valkey", "version": "0.2.2", "acknowledgeIncompatible": true}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rel, err := cfg.Releases.Deployed("valkey")
	require.NoError(t, err)
	assert.Equal(t, "0.2.2", rel.Chart.Metadata.Version)
	assert.Equal(t, acknowledgeValues("2.0.0-rc.1")["compatibility"], rel.Config["compatibility"])
}

func hubEntry() extensionSummary {
	ext := chartEntry("plugin-hub", "plugin", map[string]any{
		"ref": "oci://ghcr.io/openeverest/charts/plugin-hub", "version": "0.1.3",
	})
	ext.Install = map[string]any{"helm": map[string]any{"releaseName": "plugin-hub", "namespace": "openeverest-system"}}
	return ext
}

func deployedRelease(name, namespace, chartName, version string) *release.Release {
	ch := demoChart(version)
	ch.Metadata.Name = chartName
	ch.Metadata.AppVersion = "app-" + version
	return &release.Release{Name: name, Namespace: namespace, Version: 1,
		Info: &release.Info{Status: release.StatusDeployed}, Chart: ch}
}

// As a subchart of the core chart, plugin-hub runs in the core release, so the
// catalog's release name does not match; it must still recognise itself.
func TestInstallerRecognisesItselfAsSubchart(t *testing.T) {
	inst := &installer{selfRelease: "everest", selfNamespace: "openeverest-system",
		selfChartVersion: "0.1.2", selfAppVersion: "0.1.0"}
	index := extensionIndex{Extensions: append(testIndex().Extensions, hubEntry())}
	rels := []*release.Release{deployedRelease("everest", "openeverest-system", "everest", "2.0.0")}

	assert.Equal(t, "plugin:plugin-hub", inst.selfKey(index))
	assert.Equal(t, map[string]releaseInfo{"plugin:plugin-hub": {
		Release: "everest", Namespace: "openeverest-system", Status: "deployed",
		ChartVersion: "0.1.2", AppVersion: "0.1.0",
	}}, inst.matchReleases(nil, rels, index))

	// Without the chart's versions, the core chart's must not be reported.
	inst.selfChartVersion, inst.selfAppVersion = "", ""
	got := inst.matchReleases(nil, rels, index)["plugin:plugin-hub"]
	assert.Empty(t, got.ChartVersion)
	assert.Empty(t, got.AppVersion)
}

func TestInstallerRecognisesItselfStandalone(t *testing.T) {
	inst := &installer{selfRelease: "hub", selfNamespace: "tools"}
	index := extensionIndex{Extensions: []extensionSummary{hubEntry()}}
	rels := []*release.Release{
		deployedRelease("hub", "tools", "plugin-hub", "0.1.1"),
		// Not this pod's release, even though it matches the catalog.
		deployedRelease("plugin-hub", "openeverest-system", "plugin-hub", "0.0.9"),
	}

	assert.Equal(t, map[string]releaseInfo{"plugin:plugin-hub": {
		Release: "hub", Namespace: "tools", Status: "deployed",
		ChartVersion: "0.1.1", AppVersion: "app-0.1.1",
	}}, inst.matchReleases(nil, rels, index))
}

func TestInstallerMarksUnrelatedReleaseAsOwnershipConflict(t *testing.T) {
	index := extensionIndex{Extensions: []extensionSummary{
		chartEntry("demo", "provider", map[string]any{
			"ref": "oci://example.test/charts/demo", "version": "1.0.0",
		}),
	}}
	t.Setenv(podNamespaceEnv, "openeverest-system")
	rel := deployedRelease("demo", "openeverest-system", "unrelated", "1.0.0")

	releases := (&installer{}).matchReleases(nil, []*release.Release{rel}, index)
	require.Contains(t, releases, "provider:demo")
	assert.Contains(t, releases["provider:demo"].OwnershipConflict, "manage it with helm directly")
}

// fakeReleaseConfigs returns a releaseConfig that serves, for each namespace,
// a Helm configuration holding that namespace's releases, and the namespaces
// asked for. An unknown namespace has no releases; "" fails like
// actionConfig does.
func fakeReleaseConfigs(t *testing.T, byNamespace map[string][]*release.Release) (func(string) (*action.Configuration, error), func() []string) {
	t.Helper()
	var asked []string
	return func(namespace string) (*action.Configuration, error) {
		asked = append(asked, namespace)
		if namespace == "" {
			return (&installer{}).actionConfig(namespace)
		}
		cfg := memoryConfig(t)
		for _, rel := range byNamespace[namespace] {
			require.NoError(t, cfg.Releases.Create(rel))
		}
		return cfg, nil
	}, func() []string { return asked }
}

// releasesFor reads the namespaces installs go to: the core namespace for an
// entry that names none, the catalog's namespace otherwise, and the hub's own
// release's (#74).
func TestReleasesForListsTheNamespacesExtensionsInstallInto(t *testing.T) {
	setCoreEnv(t, "", "", "openeverest-system")
	demoRef := map[string]any{"ref": "oci://example.test/charts/demo", "version": "1.0.0"}
	tools := chartEntry("tools-plugin", "plugin", map[string]any{
		"ref": "oci://example.test/charts/tools-plugin", "version": "0.2.0",
	})
	tools.Install = map[string]any{"helm": map[string]any{"namespace": "tools"}}
	failed := chartEntry("broken", "provider", map[string]any{
		"ref": "oci://example.test/charts/broken", "version": "0.1.0",
	})
	index := extensionIndex{Extensions: []extensionSummary{
		chartEntry("demo", "provider", demoRef), tools, failed, hubEntry(),
	}}
	failedRel := deployedRelease("broken", "openeverest-system", "broken", "0.1.0")
	failedRel.Info.Status = release.StatusFailed
	newConfig, asked := fakeReleaseConfigs(t, map[string][]*release.Release{
		"openeverest-system": {
			deployedRelease("demo", "openeverest-system", "demo", "1.0.0"),
			deployedRelease("openeverest", "openeverest-system", "openeverest", "2.0.0"),
			failedRel,
		},
		"tools": {deployedRelease("tools-plugin", "tools", "tools-plugin", "0.2.0")},
		// Not a namespace the hub installs into: never read.
		"elsewhere": {deployedRelease("demo", "elsewhere", "demo", "0.9.0")},
	})
	inst := &installer{selfRelease: "openeverest", selfNamespace: "openeverest-system",
		selfChartVersion: "0.5.1", selfAppVersion: "0.5.1", releaseConfig: newConfig}

	got, err := inst.releasesFor(index)
	require.NoError(t, err)
	assert.Equal(t, []string{"openeverest-system", "tools"}, asked())
	assert.Equal(t, map[string]releaseInfo{
		"provider:demo": {
			Release: "demo", Namespace: "openeverest-system", Status: "deployed",
			ChartVersion: "1.0.0", AppVersion: "app-1.0.0",
		},
		"plugin:tools-plugin": {
			Release: "tools-plugin", Namespace: "tools", Status: "deployed",
			ChartVersion: "0.2.0", AppVersion: "app-0.2.0",
		},
		"provider:broken": {
			Release: "broken", Namespace: "openeverest-system", Status: "failed",
			ChartVersion: "0.1.0", AppVersion: "app-0.1.0", FailedInstall: true,
		},
		"plugin:plugin-hub": {
			Release: "openeverest", Namespace: "openeverest-system", Status: "deployed",
			ChartVersion: "0.5.1", AppVersion: "0.5.1",
		},
	}, got)
}

// Without a namespace for core, the entries that install there can't be
// matched, which is reported; the others still are.
func TestReleasesForReportsAnUnknownCoreNamespace(t *testing.T) {
	setCoreEnv(t, "", "", "")
	tools := chartEntry("tools-plugin", "plugin", map[string]any{
		"ref": "oci://example.test/charts/tools-plugin", "version": "0.2.0",
	})
	tools.Install = map[string]any{"helm": map[string]any{"namespace": "tools"}}
	index := extensionIndex{Extensions: []extensionSummary{
		chartEntry("demo", "provider", map[string]any{"ref": "oci://example.test/charts/demo", "version": "1.0.0"}),
		tools,
	}}
	newConfig, asked := fakeReleaseConfigs(t, map[string][]*release.Release{
		"tools": {deployedRelease("tools-plugin", "tools", "tools-plugin", "0.2.0")},
	})

	got, err := (&installer{releaseConfig: newConfig}).releasesFor(index)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "openeverest.namespace")
	assert.Equal(t, []string{"", "tools"}, asked())
	assert.Equal(t, map[string]releaseInfo{"plugin:tools-plugin": {
		Release: "tools-plugin", Namespace: "tools", Status: "deployed",
		ChartVersion: "0.2.0", AppVersion: "app-0.2.0",
	}}, got)
}

func TestInstallerRefusesToModifyItselfAsSubchart(t *testing.T) {
	fakeCore(t, reply(http.StatusOK, reviewScope("all")), nil)
	index, err := json.Marshal(extensionIndex{Extensions: []extensionSummary{hubEntry()}})
	require.NoError(t, err)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(index)
	}))
	defer hub.Close()
	inst := &installer{enabled: true, selfRelease: "everest", selfNamespace: "openeverest-system"}
	op := func(context.Context, installTarget, actionRequest) (releaseInfo, error) {
		t.Fatal("plugin-hub must not run Helm on itself")
		return releaseInfo{}, nil
	}

	for _, verb := range []string{"install", "uninstall"} {
		req := httptest.NewRequest(http.MethodPost, "/api/"+verb, strings.NewReader(`{"type": "plugin", "name": "plugin-hub"}`))
		req.Header.Set("Authorization", "Bearer token")
		rec := httptest.NewRecorder()
		makeInstallerActionHandler(inst, newCatalogCache(hub.URL, time.Minute), verb, op)(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, verb)
		assert.Contains(t, rec.Body.String(), "cannot "+verb+" itself", verb)
	}
}

func TestChartName(t *testing.T) {
	for ref, want := range map[string]string{
		"oci://ghcr.io/openeverest/charts/plugin-hub":            "plugin-hub",
		"oci://ghcr.io/openeverest/charts/plugin-hub:0.1.2":      "plugin-hub",
		"oci://ghcr.io/openeverest/charts/plugin-hub@sha256:abc": "plugin-hub",
		"oci://ghcr.io/openeverest/charts/plugin-hub-extra":      "plugin-hub-extra",
		"": "",
	} {
		assert.Equal(t, want, chartName(ref), ref)
	}
}

func TestInstallValuesTellTheChartWhereCoreIs(t *testing.T) {
	setCoreEnv(t, "", "", "everest-system")
	target := installTarget{
		Name: "demo", Release: "demo", ChartRef: "oci://example.test/charts/demo",
		DefaultValues: map[string]any{
			"openeverest": map[string]any{"url": "http://catalog.example", "monitoring": true},
			"image":       map[string]any{"tag": "1.0"},
		},
	}

	got := (&installer{}).installValues(target, acknowledgeValues("2.1.0"))

	assert.Equal(t, map[string]any{
		// Injected values win over the catalog's, which cannot know the cluster.
		"openeverest": map[string]any{
			"url":        "http://openeverest-server.everest-system.svc:8080",
			"namespace":  "everest-system",
			"monitoring": true,
		},
		"image":         map[string]any{"tag": "1.0"},
		"compatibility": map[string]any{"acknowledge": map[string]any{"coreVersion": "2.1.0"}},
	}, got)
}

func TestUpgradeRefreshesWhereCoreIsAndKeepsOtherValues(t *testing.T) {
	setCoreEnv(t, "http://core.example:8080", "openeverest-system", "openeverest-system")
	cfg := memoryConfig(t)
	installed := revision(1, release.StatusDeployed)
	installed.Config = map[string]any{
		"openeverest": map[string]any{"url": "http://stale:8080", "namespace": "everest-system", "monitoring": true},
		"replicas":    3,
	}
	require.NoError(t, cfg.Releases.Create(installed))
	target := installTarget{Name: "demo", Release: "demo", Namespace: "openeverest-system",
		ChartRef: "oci://example.test/charts/demo"}

	// The upgrade upgradeLocked runs.
	up := action.NewUpgrade(cfg)
	up.Namespace = target.Namespace
	up.ResetThenReuseValues = true
	rel, err := up.RunWithContext(context.Background(), target.Release, demoChart("0.7.0"),
		(&installer{}).withCoreValues(target, nil))
	require.NoError(t, err)

	assert.Equal(t, map[string]any{
		"openeverest": map[string]any{"url": "http://core.example:8080", "namespace": "openeverest-system", "monitoring": true},
		"replicas":    3,
	}, rel.Config)
}

func TestWithCoreValuesLeavesPluginHubAlone(t *testing.T) {
	setCoreEnv(t, "", "", "openeverest-system")
	self, err := targetFromEntry(hubEntry())
	require.NoError(t, err)
	vals := map[string]any{"image": map[string]any{"tag": "0.4.0"}}

	assert.Equal(t, vals, (&installer{}).withCoreValues(self, vals))
}

func TestInstallerStatusSaysWhereCoreIs(t *testing.T) {
	setCoreEnv(t, "", "", "everest-system")
	rec := httptest.NewRecorder()
	makeInstallerStatusHandler(&installer{}, nil)(rec, httptest.NewRequest(http.MethodGet, "/api/installer", nil))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"enabled": false, "canInstall": false, "openeverest": {
		"url": "http://openeverest-server.everest-system.svc:8080", "namespace": "everest-system"}}`, rec.Body.String())
}

// Instances of a provider release from before the Provider rename
// (openeverest/openeverest#4189) still name the old Provider, and uninstalling
// the provider must warn about them too.
func TestInstancesUsingCountsPreRenameProviderName(t *testing.T) {
	instance := func(namespace, name, provider string) runtime.Object {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": instanceGVR.GroupVersion().String(),
			"kind":       "Instance",
			"metadata":   map[string]any{"namespace": namespace, "name": name},
			"spec":       map[string]any{"providerRef": map[string]any{"name": provider}},
		}}
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{instanceGVR: "InstanceList"},
		instance("a", "new", "cassandra"),
		instance("b", "old", "provider-cassandra"),
		instance("c", "other", "everest-cassandra"),
		instance("d", "pg", "percona-postgresql"),
	)
	inst := &installer{dynamicClient: func() (dynamic.Interface, error) { return client, nil }}

	got, err := inst.instancesUsing("cassandra")
	require.NoError(t, err)
	assert.Equal(t, []string{"a/new", "b/old"}, got)
}
