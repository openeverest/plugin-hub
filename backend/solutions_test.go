package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func solutionTestIndex() extensionIndex {
	return extensionIndex{
		Extensions: []extensionSummary{
			chartEntry("storage", "provider", map[string]any{
				"ref": "oci://example/storage", "version": "1.0.0",
			}),
			chartEntry("engine", "provider", map[string]any{
				"ref": "oci://example/engine", "version": "1.0.0",
			}),
			chartEntry("explorer", "plugin", map[string]any{
				"ref": "oci://example/explorer", "version": "1.0.0",
			}),
		},
		Solutions: []solutionSummary{
			{
				Name: "analytics",
				Requirements: []solutionRequirement{
					{
						ID:           "object-storage",
						DisplayName:  "Object storage",
						Capability:   "object-storage.s3",
						ResourceKind: "BackupStorage",
						Satisfiers: []solutionSatisfier{
							{ExtensionRef: extensionRef{Type: "provider", Name: "storage"}},
						},
					},
				},
				Components: []solutionComponent{
					{
						ID:           "explorer",
						DisplayName:  "Explorer",
						ExtensionRef: extensionRef{Type: "plugin", Name: "explorer"},
						DependsOn:    []string{"engine"},
					},
					{
						ID:           "engine",
						DisplayName:  "Engine",
						ExtensionRef: extensionRef{Type: "provider", Name: "engine"},
						Requires:     []string{"object-storage"},
					},
				},
			},
		},
	}
}

func testVersionResolver(_ context.Context, target installTarget) (string, error) {
	return target.Version, nil
}

func TestBuildSolutionPlanOrdersAndResolvesActions(t *testing.T) {
	plan, err := buildSolutionPlan(
		t.Context(),
		solutionTestIndex(),
		solutionPlanRequest{
			Solution:     "analytics",
			Requirements: map[string]string{"object-storage": "provider:storage"},
		},
		[]installedExtension{{Type: "plugin", Name: "explorer", Version: "1.0.0"}},
		map[string]releaseInfo{
			"provider:engine": {
				Release: "engine", Namespace: "everest-system", ChartVersion: "0.9.0", Status: "deployed",
			},
		},
		solutionResources{},
		testVersionResolver,
	)
	require.NoError(t, err)
	require.Len(t, plan.Steps, 3)
	assert.Equal(t, []string{"object-storage", "engine", "explorer"}, []string{
		plan.Steps[0].ID, plan.Steps[1].ID, plan.Steps[2].ID,
	})
	assert.Equal(t, "install", plan.Steps[0].Action)
	assert.Equal(t, "upgrade", plan.Steps[1].Action)
	assert.Equal(t, "managed", plan.Steps[2].Status)
	assert.Empty(t, plan.Blockers)
}

func TestBuildSolutionPlanDeduplicatesExtensionReferences(t *testing.T) {
	index := solutionTestIndex()
	index.Solutions[0].Components = append(index.Solutions[0].Components, solutionComponent{
		ID:           "storage-provider",
		DisplayName:  "Storage provider",
		ExtensionRef: extensionRef{Type: "provider", Name: "storage"},
	})

	plan, err := buildSolutionPlan(
		t.Context(),
		index,
		solutionPlanRequest{
			Solution:     "analytics",
			Requirements: map[string]string{"object-storage": "provider:storage"},
		},
		nil,
		nil,
		solutionResources{},
		testVersionResolver,
	)
	require.NoError(t, err)
	actions := 0
	for _, step := range plan.Steps {
		if step.Action != "" {
			actions++
		}
	}
	assert.Equal(t, 3, actions)
	assert.Equal(t, "included", plan.Steps[len(plan.Steps)-1].Status)
}

func TestBuildSolutionPlanRejectsInvalidSelections(t *testing.T) {
	_, err := buildSolutionPlan(
		t.Context(),
		solutionTestIndex(),
		solutionPlanRequest{
			Solution:     "analytics",
			Requirements: map[string]string{"object-storage": "provider:unknown"},
		},
		nil,
		nil,
		solutionResources{},
		testVersionResolver,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `requirement "object-storage" cannot use provider:unknown`)

	_, err = buildSolutionPlan(
		t.Context(),
		solutionTestIndex(),
		solutionPlanRequest{
			Solution:   "analytics",
			Components: map[string]bool{"engine": false},
		},
		nil,
		nil,
		solutionResources{},
		testVersionResolver,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `required component "engine" cannot be disabled`)

	_, err = buildSolutionPlan(
		t.Context(),
		solutionTestIndex(),
		solutionPlanRequest{
			Solution:   "analytics",
			Components: map[string]bool{"unknown": true},
		},
		nil,
		nil,
		solutionResources{},
		testVersionResolver,
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown solution component "unknown"`)
}

func TestBuildSolutionPlanReportsMissingCatalogEntries(t *testing.T) {
	index := solutionTestIndex()
	index.Extensions = index.Extensions[1:]

	plan, err := buildSolutionPlan(
		t.Context(),
		index,
		solutionPlanRequest{
			Solution:     "analytics",
			Requirements: map[string]string{"object-storage": "provider:storage"},
		},
		nil,
		nil,
		solutionResources{},
		testVersionResolver,
	)
	require.NoError(t, err)
	assert.NotEmpty(t, plan.Blockers)
	assert.Equal(t, "blocked", plan.Steps[0].Status)
	assert.Equal(t, "install", plan.Steps[1].Action)
	assert.Equal(t, "install", plan.Steps[2].Action)
}

func TestBuildSolutionPlanRetriesFailedUpgrade(t *testing.T) {
	plan, err := buildSolutionPlan(
		t.Context(),
		solutionTestIndex(),
		solutionPlanRequest{Solution: "analytics"},
		nil,
		map[string]releaseInfo{
			"provider:engine": {
				Release: "engine", Namespace: "everest-system",
				ChartVersion: "1.0.0", Status: "failed",
			},
		},
		solutionResources{},
		testVersionResolver,
	)
	require.NoError(t, err)
	assert.Equal(t, "retry", plan.Steps[1].Status)
	assert.Equal(t, "upgrade", plan.Steps[1].Action)
}

func backupStorage(namespace, name, class, accepted string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "backup.openeverest.io/v1alpha1",
		"kind":       "BackupStorage",
		"metadata": map[string]any{
			"name": name, "namespace": namespace,
		},
		"spec": map[string]any{
			"backupStorageClassRef": map[string]any{"name": class},
		},
		"status": map[string]any{
			"conditions": []any{map[string]any{
				"type": "Accepted", "status": accepted, "reason": "Pending",
			}},
		},
	}}
}

func TestBuildSolutionPlanDiscoversExistingRequirementIdentity(t *testing.T) {
	index := solutionTestIndex()
	selection := "resource:BackupStorage:analytics:s3-main"
	plan, err := buildSolutionPlan(
		t.Context(),
		index,
		solutionPlanRequest{
			Solution:     "analytics",
			Requirements: map[string]string{"object-storage": selection},
		},
		nil,
		nil,
		solutionResources{
			backupStorages: []unstructured.Unstructured{
				backupStorage("analytics", "s3-main", "s3", string(metav1.ConditionTrue)),
				backupStorage("analytics", "gcs", "gcs", string(metav1.ConditionTrue)),
			},
		},
		testVersionResolver,
	)
	require.NoError(t, err)
	require.Len(t, plan.Steps[0].Candidates, 1)
	assert.Equal(t, "analytics/s3-main", plan.Steps[0].Resource.Namespace+"/"+plan.Steps[0].Resource.Name)
	assert.Equal(t, selection, plan.Steps[0].Resource.Selection)
	assert.Empty(t, plan.Blockers)
}

func TestBuildSolutionPlanBlocksMissingOrUnreadyExistingRequirement(t *testing.T) {
	pending := backupStorage("analytics", "s3-main", "s3", string(metav1.ConditionUnknown))
	for _, tc := range []struct {
		name      string
		selection string
		resources solutionResources
		message   string
	}{
		{
			name:    "no object",
			message: "no existing BackupStorage",
		},
		{
			name:      "selected object is pending",
			selection: "resource:BackupStorage:analytics:s3-main",
			resources: solutionResources{backupStorages: []unstructured.Unstructured{pending}},
			message:   "not ready",
		},
		{
			name:      "selection disappeared",
			selection: "resource:BackupStorage:analytics:deleted",
			resources: solutionResources{backupStorages: []unstructured.Unstructured{pending}},
			message:   "no longer matches",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := buildSolutionPlan(
				t.Context(),
				solutionTestIndex(),
				solutionPlanRequest{
					Solution:     "analytics",
					Requirements: map[string]string{"object-storage": tc.selection},
				},
				nil,
				nil,
				tc.resources,
				testVersionResolver,
			)
			require.NoError(t, err)
			assert.Equal(t, "blocked", plan.Steps[0].Status)
			assert.Contains(t, plan.Blockers[0], tc.message)
		})
	}
}

func TestBuildSolutionPlanTreatsProviderInstallAsSeparateFromResourceReadiness(t *testing.T) {
	plan, err := buildSolutionPlan(
		t.Context(),
		solutionTestIndex(),
		solutionPlanRequest{
			Solution:     "analytics",
			Requirements: map[string]string{"object-storage": "provider:storage"},
		},
		nil,
		nil,
		solutionResources{},
		testVersionResolver,
	)
	require.NoError(t, err)
	assert.Equal(t, "install", plan.Steps[0].Action)
	assert.Contains(t, plan.Steps[0].Message, "does not create the BackupStorage")
}

func TestDiscoverRequirementCandidatesMatchesPostgreSQLInstancesByProvider(t *testing.T) {
	index := solutionTestIndex()
	index.Extensions[0].Provider = map[string]any{
		"providerName":     "provider-storage",
		"supportedEngines": []any{"postgresql"},
	}
	requirement := solutionRequirement{
		Capability: "postgresql.instance", ResourceKind: "Instance",
	}
	resources := solutionResources{instances: []unstructured.Unstructured{{
		Object: map[string]any{
			"metadata": map[string]any{"namespace": "data", "name": "catalog"},
			"spec": map[string]any{
				"providerRef": map[string]any{"name": "provider-storage"},
			},
			"status": map[string]any{"phase": "Provisioned"},
		},
	}, {
		Object: map[string]any{
			"metadata": map[string]any{"namespace": "data", "name": "other-engine"},
			"spec": map[string]any{
				"providerRef": map[string]any{"name": "provider-engine"},
			},
			"status": map[string]any{"phase": "Provisioned"},
		},
	}}}

	candidates := discoverRequirementCandidates(index, requirement, resources)
	require.Len(t, candidates, 1)
	assert.Equal(t, "resource:Instance:data:catalog", candidates[0].Selection)
	assert.True(t, candidates[0].Ready)
}
