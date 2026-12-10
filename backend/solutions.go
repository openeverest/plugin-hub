package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/openeverest/openeverest/v2/contract"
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
}

type solutionPlanResponse struct {
	Solution string             `json:"solution"`
	Steps    []solutionPlanStep `json:"steps"`
	Blockers []string           `json:"blockers,omitempty"`
}

type solutionVersionResolver func(context.Context, installTarget) (string, error)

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
			everestAPIURL(),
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
		plan, err := buildSolutionPlan(r.Context(), index, req, installed, releases, resolveVersion)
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

	for _, requirement := range solution.Requirements {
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
		}
		if choice != useExistingRequirement {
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
		plan.addExtensionStep(ctx, index, step, installed, releases, resolveVersion, seenRefs)
	}

	return plan, nil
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
	name := target.Name
	if target.Type == "provider" && target.ProviderName != "" {
		name = target.ProviderName
	}
	for _, extension := range installed {
		if extension.Type == target.Type && extension.Name == name {
			return true
		}
	}
	return false
}

func registerSolutionRoutes(mux *http.ServeMux, inst *installer, cache *catalogCache) {
	mux.HandleFunc("POST /api/solutions/plan", makeSolutionPlanHandler(inst, cache))
}
