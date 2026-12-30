package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"

	backupv1 "github.com/openeverest/openeverest/api/v2/backup/v1"
	"github.com/openeverest/openeverest/api/v2/contract"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const useExistingRequirement = "existing"

type solutionPlanRequest struct {
	Solution     string            `json:"solution"`
	Requirements map[string]string `json:"requirements,omitempty"`
	Components   map[string]bool   `json:"components,omitempty"`
}

type solutionPlanExtension struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type solutionPlanStep struct {
	ID             string                 `json:"id"`
	Kind           string                 `json:"kind"`
	DisplayName    string                 `json:"displayName"`
	Description    string                 `json:"description,omitempty"`
	Extension      *solutionPlanExtension `json:"extension,omitempty"`
	Status         string                 `json:"status"`
	Action         string                 `json:"action,omitempty"`
	Version        string                 `json:"version,omitempty"`
	CurrentVersion string                 `json:"currentVersion,omitempty"`
	Release        string                 `json:"release,omitempty"`
	Namespace      string                 `json:"namespace,omitempty"`
	Message        string                 `json:"message,omitempty"`
	Resource       *solutionPlanResource  `json:"resource,omitempty"`
	Candidates     []solutionPlanResource `json:"candidates,omitempty"`
}

type solutionPlanResource struct {
	Selection string `json:"selection"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Ready     bool   `json:"ready"`
	Message   string `json:"message,omitempty"`
}

type solutionPlanResponse struct {
	Solution string             `json:"solution"`
	Steps    []solutionPlanStep `json:"steps"`
	Blockers []string           `json:"blockers,omitempty"`
}

type solutionVersionResolver func(context.Context, installTarget) (string, error)

type solutionResources struct {
	instances      []unstructured.Unstructured
	backupStorages []unstructured.Unstructured
}

var backupStorageGVR = backupv1.GroupVersion.WithResource("backupstorages")

func (i *installer) discoverSolutionResources(
	ctx context.Context,
	index extensionIndex,
	solutionName string,
) (solutionResources, error) {
	kinds := map[string]bool{}
	for _, solution := range index.Solutions {
		if solution.Name != solutionName {
			continue
		}
		for _, requirement := range solution.Requirements {
			kinds[requirement.ResourceKind] = true
		}
	}
	var out solutionResources
	if !kinds["Instance"] && !kinds["BackupStorage"] {
		return out, nil
	}
	client, err := i.kubeClient()
	if err != nil {
		return out, err
	}
	if kinds["Instance"] {
		list, listErr := client.Resource(instanceGVR).Namespace(metav1.NamespaceAll).
			List(ctx, metav1.ListOptions{})
		switch {
		case apierrors.IsNotFound(listErr):
		case listErr != nil:
			return out, fmt.Errorf("list Instances: %w", listErr)
		default:
			out.instances = list.Items
		}
	}
	if kinds["BackupStorage"] {
		list, listErr := client.Resource(backupStorageGVR).Namespace(metav1.NamespaceAll).
			List(ctx, metav1.ListOptions{})
		switch {
		case apierrors.IsNotFound(listErr):
		case listErr != nil:
			return out, fmt.Errorf("list BackupStorages: %w", listErr)
		default:
			out.backupStorages = list.Items
		}
	}
	return out, nil
}

func makeSolutionPlanHandler(inst *installer, cache *catalogCache) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req solutionPlanRequest
		decoder := json.NewDecoder(io.LimitReader(r.Body, maxActionBodyBytes))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil || req.Solution == "" {
			apiError(w, http.StatusBadRequest, "invalid request body")
			return
		}

		_, index, ok := authorizeAdmin(w, r, inst, cache, "plan solutions")
		if !ok {
			return
		}
		installed, err := fetchInstalled(
			openeverestURL(),
			clusterName(),
			resolveAuthHeader(r),
		)
		if err != nil {
			apiError(w, http.StatusBadGateway, "could not inspect installed extensions: "+err.Error())
			return
		}
		releases, err := inst.releasesFor(index)
		if err != nil {
			apiError(w, http.StatusBadGateway, "could not inspect Helm releases: "+err.Error())
			return
		}
		resources, err := inst.discoverSolutionResources(r.Context(), index, req.Solution)
		if err != nil {
			apiError(w, http.StatusBadGateway, "could not inspect solution prerequisites: "+err.Error())
			return
		}
		resolveVersion := func(ctx context.Context, target installTarget) (string, error) {
			check, err := inst.compatCheck(ctx, target)
			if err != nil {
				return "", err
			}
			if check.checked && newestInstallable(check.verdicts, "") == "" {
				return "", errors.New(noReleaseSupports(target.Name, check.window.coreVersion))
			}
			return pickVersion(target, "", check)
		}
		plan, err := buildSolutionPlan(r.Context(), index, req, installed, releases, resources, resolveVersion)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, plan)
	}
}

func buildSolutionPlan(
	ctx context.Context,
	index extensionIndex,
	req solutionPlanRequest,
	installed []installedExtension,
	releases map[string]releaseInfo,
	resources solutionResources,
	resolveVersion solutionVersionResolver,
) (solutionPlanResponse, error) {
	solution, err := findSolution(index, req.Solution)
	if err != nil {
		return solutionPlanResponse{}, err
	}
	requirementIDs := make(map[string]solutionRequirement, len(solution.Requirements))
	for _, requirement := range solution.Requirements {
		requirementIDs[requirement.ID] = requirement
	}
	componentIDs := make(map[string]solutionComponent, len(solution.Components))
	for _, component := range solution.Components {
		componentIDs[component.ID] = component
	}
	for id := range req.Requirements {
		if _, ok := requirementIDs[id]; !ok {
			return solutionPlanResponse{}, fmt.Errorf("unknown solution requirement %q", id)
		}
	}
	for id := range req.Components {
		if _, ok := componentIDs[id]; !ok {
			return solutionPlanResponse{}, fmt.Errorf("unknown solution component %q", id)
		}
	}

	selectedComponents := make(map[string]bool, len(solution.Components))
	for _, component := range solution.Components {
		selected, specified := req.Components[component.ID]
		switch {
		case specified && !selected && component.Role != "optional":
			return solutionPlanResponse{}, fmt.Errorf("required component %q cannot be disabled", component.ID)
		case specified:
			selectedComponents[component.ID] = selected
		default:
			selectedComponents[component.ID] = component.Role != "optional"
		}
	}
	changed := true
	for changed {
		changed = false
		for _, component := range solution.Components {
			if !selectedComponents[component.ID] {
				continue
			}
			for _, dependency := range component.DependsOn {
				if _, ok := componentIDs[dependency]; !ok {
					return solutionPlanResponse{}, fmt.Errorf(
						"solution component %q depends on unknown component %q",
						component.ID,
						dependency,
					)
				}
				if !selectedComponents[dependency] {
					selectedComponents[dependency] = true
					changed = true
				}
			}
		}
	}

	ordered, err := orderedSolutionComponents(solution.Components)
	if err != nil {
		return solutionPlanResponse{}, err
	}
	plan := solutionPlanResponse{
		Solution: solution.Name,
		Steps:    make([]solutionPlanStep, 0, len(solution.Requirements)+len(solution.Components)),
	}
	seenRefs := map[string]struct{}{}
	selectedResources := map[string]solutionPlanResource{}

	for _, requirement := range solution.Requirements {
		candidates := discoverRequirementCandidates(index, requirement, resources)
		choice := req.Requirements[requirement.ID]
		if choice == "" {
			choice = useExistingRequirement
		}
		step := solutionPlanStep{
			ID:          requirement.ID,
			Kind:        "requirement",
			DisplayName: requirement.DisplayName,
			Description: requirement.Description,
			Status:      "existing",
			Candidates:  candidates,
		}
		if choice == useExistingRequirement {
			switch {
			case len(candidates) == 0:
				step.Status = "blocked"
				step.Message = fmt.Sprintf(
					"no existing %s matches capability %s; install a satisfier or create one first",
					requirement.ResourceKind, requirement.Capability,
				)
			default:
				ready := 0
				for _, candidate := range candidates {
					if candidate.Ready {
						ready++
					}
				}
				step.Status = "blocked"
				if ready == 0 {
					step.Message = fmt.Sprintf(
						"matching %ss exist, but none are ready; wait for one to become ready",
						requirement.ResourceKind,
					)
				} else {
					step.Message = fmt.Sprintf("select an existing %s from the matching candidates", requirement.ResourceKind)
				}
			}
		} else if resourceSelection(choice) {
			selected, ok := selectedSolutionResource(choice, candidates)
			if !ok {
				step.Status = "blocked"
				step.Message = fmt.Sprintf("selected %s no longer matches capability %s", requirement.ResourceKind, requirement.Capability)
			} else {
				step.Resource = &selected
				selectedResources[requirement.ID] = selected
				if !selected.Ready {
					step.Status = "blocked"
					step.Message = selected.Message
					if step.Message == "" {
						step.Message = "the selected prerequisite is not ready"
					}
				}
			}
		} else {
			ref, err := parseSolutionExtensionRef(choice)
			if err != nil {
				return solutionPlanResponse{}, fmt.Errorf("requirement %q: %w", requirement.ID, err)
			}
			allowed := false
			for _, satisfier := range requirement.Satisfiers {
				if satisfier.ExtensionRef == ref {
					allowed = true
					break
				}
			}
			if !allowed {
				return solutionPlanResponse{}, fmt.Errorf(
					"requirement %q cannot use %s:%s",
					requirement.ID,
					ref.Type,
					ref.Name,
				)
			}
			step.Extension = &solutionPlanExtension{Type: ref.Type, Name: ref.Name}
			step.Message = fmt.Sprintf(
				"extension installation is separate from prerequisite readiness; this provider does not create the %s",
				requirement.ResourceKind,
			)
		}
		if step.Status == "blocked" {
			plan.Blockers = append(plan.Blockers, step.DisplayName+": "+step.Message)
			plan.Steps = append(plan.Steps, step)
			continue
		}
		plan.addExtensionStep(ctx, index, step, installed, releases, resolveVersion, seenRefs)
	}

	for _, component := range ordered {
		if !selectedComponents[component.ID] {
			continue
		}
		for _, requirement := range component.Requires {
			if _, ok := requirementIDs[requirement]; !ok {
				return solutionPlanResponse{}, fmt.Errorf(
					"solution component %q requires unknown requirement %q",
					component.ID,
					requirement,
				)
			}
		}
		var requirementNamespaces []string
		for _, requirement := range component.Requires {
			if resource, ok := selectedResources[requirement]; ok {
				requirementNamespaces = append(requirementNamespaces, resource.Namespace)
			}
		}
		step := solutionPlanStep{
			ID:          component.ID,
			Kind:        "component",
			DisplayName: component.DisplayName,
			Description: component.Description,
			Extension: &solutionPlanExtension{
				Type: component.ExtensionRef.Type,
				Name: component.ExtensionRef.Name,
			},
		}
		if message := prerequisiteNamespaceMismatch(requirementNamespaces); message != "" {
			step.Status = "blocked"
			step.Message = message
			plan.Blockers = append(plan.Blockers, step.DisplayName+": "+step.Message)
			plan.Steps = append(plan.Steps, step)
			continue
		}
		plan.addExtensionStep(ctx, index, step, installed, releases, resolveVersion, seenRefs)
	}

	return plan, nil
}

func resourceSelection(value string) bool {
	return strings.HasPrefix(value, "resource:")
}

func selectedSolutionResource(
	selection string,
	candidates []solutionPlanResource,
) (solutionPlanResource, bool) {
	for _, candidate := range candidates {
		if candidate.Selection == selection {
			return candidate, true
		}
	}
	return solutionPlanResource{}, false
}

func discoverRequirementCandidates(
	index extensionIndex,
	requirement solutionRequirement,
	resources solutionResources,
) []solutionPlanResource {
	var candidates []solutionPlanResource
	switch requirement.ResourceKind {
	case "Instance":
		engine, ok := strings.CutSuffix(requirement.Capability, ".instance")
		if !ok {
			return nil
		}
		providers := providerNamesForEngine(index, engine)
		for _, item := range resources.instances {
			provider, _, _ := unstructured.NestedString(item.Object, "spec", "providerRef", "name")
			if !providers[provider] || item.GetDeletionTimestamp() != nil {
				continue
			}
			phase, _, _ := unstructured.NestedString(item.Object, "status", "phase")
			ready := phase == "Provisioned" && statusIsCurrent(item)
			message := ""
			if !ready {
				message = fmt.Sprintf("Instance is %s; it must be Provisioned and current", valueOrPending(phase))
			}
			candidates = append(candidates, newSolutionPlanResource("Instance", item, ready, message))
		}
	case "BackupStorage":
		implementation, ok := strings.CutPrefix(requirement.Capability, "object-storage.")
		if !ok {
			return nil
		}
		for _, item := range resources.backupStorages {
			storageType, _, _ := unstructured.NestedString(item.Object, "spec", "type")
			if storageType == "" {
				storageType, _, _ = unstructured.NestedString(
					item.Object, "spec", "backupStorageClassRef", "name",
				)
			}
			if storageType != implementation || item.GetDeletionTimestamp() != nil {
				continue
			}
			ready, message := backupStorageReadiness(item)
			candidates = append(candidates, newSolutionPlanResource("BackupStorage", item, ready, message))
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		left := candidates[i].Namespace + "/" + candidates[i].Name
		right := candidates[j].Namespace + "/" + candidates[j].Name
		return left < right
	})
	return candidates
}

func providerNamesForEngine(index extensionIndex, engine string) map[string]bool {
	out := map[string]bool{}
	for _, extension := range index.Extensions {
		if extension.Type != "provider" {
			continue
		}
		for _, name := range stringSlice(extension.Provider["supportedEngines"]) {
			if name != engine {
				continue
			}
			// Instances of a release from before the rename name the old
			// Provider; see providerNames.
			for _, providerName := range installedNames(extension) {
				out[providerName] = true
			}
		}
	}
	return out
}

func stringSlice(raw any) []string {
	switch values := raw.(type) {
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok {
				out = append(out, text)
			}
		}
		return out
	case []string:
		return values
	default:
		return nil
	}
}

func prerequisiteNamespaceMismatch(namespaces []string) string {
	unique := map[string]bool{}
	for _, namespace := range namespaces {
		unique[namespace] = true
	}
	if len(unique) <= 1 {
		return ""
	}
	ordered := make([]string, 0, len(unique))
	for namespace := range unique {
		ordered = append(ordered, namespace)
	}
	sort.Strings(ordered)
	return fmt.Sprintf(
		"selected prerequisites must be in the same namespace; found %s",
		strings.Join(ordered, ", "),
	)
}

func newSolutionPlanResource(
	kind string,
	item unstructured.Unstructured,
	ready bool,
	message string,
) solutionPlanResource {
	return solutionPlanResource{
		Selection: fmt.Sprintf("resource:%s:%s:%s", kind, item.GetNamespace(), item.GetName()),
		Kind:      kind,
		Namespace: item.GetNamespace(),
		Name:      item.GetName(),
		Ready:     ready,
		Message:   message,
	}
}

func statusIsCurrent(item unstructured.Unstructured) bool {
	observed, _, _ := unstructured.NestedInt64(item.Object, "status", "observedGeneration")
	return conditionIsCurrent(item.GetGeneration(), observed)
}

func backupStorageReadiness(item unstructured.Unstructured) (bool, string) {
	conditions, _, _ := unstructured.NestedSlice(item.Object, "status", "conditions")
	for _, raw := range conditions {
		condition, ok := raw.(map[string]any)
		if !ok || condition["type"] != "Accepted" {
			continue
		}
		observed, _, _ := unstructured.NestedInt64(condition, "observedGeneration")
		if condition["status"] == string(metav1.ConditionTrue) &&
			conditionIsCurrent(item.GetGeneration(), observed) {
			return true, ""
		}
		reason, _ := condition["reason"].(string)
		return false, fmt.Sprintf(
			"BackupStorage is not ready: %s",
			valueOrPending(reason),
		)
	}
	// Older contracts expose no readiness condition. Existence and not
	// terminating are sufficient for an API-backed reference.
	return true, ""
}

func conditionIsCurrent(generation, observed int64) bool {
	return generation == 0 || observed == generation
}

func valueOrPending(value string) string {
	if value == "" {
		return "Pending"
	}
	return value
}

func findSolution(index extensionIndex, name string) (solutionSummary, error) {
	for _, solution := range index.Solutions {
		if solution.Name == name {
			return solution, nil
		}
	}
	return solutionSummary{}, fmt.Errorf("solution %q not found in the hub catalog", name)
}

func parseSolutionExtensionRef(value string) (extensionRef, error) {
	parts := strings.Split(value, ":")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return extensionRef{}, fmt.Errorf("invalid extension reference %q", value)
	}
	return extensionRef{Type: parts[0], Name: parts[1]}, nil
}

func orderedSolutionComponents(components []solutionComponent) ([]solutionComponent, error) {
	byID := make(map[string]solutionComponent, len(components))
	for _, component := range components {
		byID[component.ID] = component
	}
	ordered := make([]solutionComponent, 0, len(components))
	visiting := map[string]bool{}
	visited := map[string]bool{}
	var visit func(string) error
	visit = func(id string) error {
		if visited[id] {
			return nil
		}
		if visiting[id] {
			return fmt.Errorf("solution component dependency cycle at %q", id)
		}
		component, ok := byID[id]
		if !ok {
			return fmt.Errorf("solution references unknown component %q", id)
		}
		visiting[id] = true
		for _, dependency := range component.DependsOn {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		delete(visiting, id)
		visited[id] = true
		ordered = append(ordered, component)
		return nil
	}
	for _, component := range components {
		if err := visit(component.ID); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}

func (plan *solutionPlanResponse) addExtensionStep(
	ctx context.Context,
	index extensionIndex,
	step solutionPlanStep,
	installed []installedExtension,
	releases map[string]releaseInfo,
	resolveVersion solutionVersionResolver,
	seenRefs map[string]struct{},
) {
	if step.Extension == nil {
		plan.Steps = append(plan.Steps, step)
		return
	}
	key := step.Extension.Type + ":" + step.Extension.Name
	if _, seen := seenRefs[key]; seen {
		step.Status = "included"
		step.Message = "already included earlier in the plan"
		plan.Steps = append(plan.Steps, step)
		return
	}
	seenRefs[key] = struct{}{}

	target, err := resolveTarget(index, step.Extension.Type, step.Extension.Name)
	if err != nil {
		step.Status = "blocked"
		step.Message = err.Error()
		plan.Blockers = append(plan.Blockers, step.DisplayName+": "+step.Message)
		plan.Steps = append(plan.Steps, step)
		return
	}
	step.Release = target.Release
	step.Namespace = target.Namespace
	version, err := resolveVersion(ctx, target)
	if err != nil {
		step.Status = "blocked"
		step.Message = err.Error()
		plan.Blockers = append(plan.Blockers, step.DisplayName+": "+step.Message)
		plan.Steps = append(plan.Steps, step)
		return
	}
	step.Version = version

	release, hasRelease := releases[key]
	if hasRelease {
		step.CurrentVersion = release.ChartVersion
	}
	if hasRelease && release.OwnershipConflict != "" {
		step.Status = "blocked"
		step.Message = release.OwnershipConflict
		plan.Blockers = append(plan.Blockers, step.DisplayName+": "+step.Message)
		plan.Steps = append(plan.Steps, step)
		return
	}
	installedByCore := extensionInstalled(installed, target)
	switch {
	case release.FailedInstall:
		step.Status = "retry"
		step.Action = "install"
	case hasRelease && release.Status == "failed":
		step.Status = "retry"
		step.Action = "upgrade"
		step.Message = "the latest Helm upgrade failed; retry it before continuing"
	case !hasRelease && installedByCore:
		step.Status = "managed"
		step.Message = "extension is installed outside the Hub-managed Helm release"
	case !hasRelease:
		step.Status = "install"
		step.Action = "install"
	case release.ChartVersion == version:
		step.Status = "ready"
	case !contract.Valid(release.ChartVersion) || !contract.Valid(version):
		step.Status = "blocked"
		step.Message = fmt.Sprintf(
			"cannot compare installed version %q with target %q",
			release.ChartVersion,
			version,
		)
		plan.Blockers = append(plan.Blockers, step.DisplayName+": "+step.Message)
	case contract.Compare(version, release.ChartVersion) > 0:
		step.Status = "upgrade"
		step.Action = "upgrade"
	default:
		step.Status = "ready"
	}
	plan.Steps = append(plan.Steps, step)
}

func extensionInstalled(installed []installedExtension, target installTarget) bool {
	names := []string{target.Name}
	if target.Type == "provider" && target.ProviderName != "" {
		names = providerNames(target.ProviderName)
	}
	for _, extension := range installed {
		if extension.Type == target.Type && slices.Contains(names, extension.Name) {
			return true
		}
	}
	return false
}

func registerSolutionRoutes(mux *http.ServeMux, inst *installer, cache *catalogCache) {
	mux.HandleFunc("POST /api/solutions/plan", makeSolutionPlanHandler(inst, cache))
}
