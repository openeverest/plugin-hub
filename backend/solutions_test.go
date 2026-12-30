package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func backupStorage(namespace, name, storageType string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "backup.openeverest.io/v1",
		"kind":       "BackupStorage",
		"metadata": map[string]any{
			"name": name, "namespace": namespace,
		},
		"spec": map[string]any{
			"type": storageType,
		},
	}}
}

func backupStorageClassRef(namespace, name, storageClass string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "backup.openeverest.io/v1",
		"kind":       "BackupStorage",
		"metadata": map[string]any{
			"name": name, "namespace": namespace, "generation": int64(2),
		},
		"spec": map[string]any{
			"backupStorageClassRef": map[string]any{"name": storageClass},
		},
		"status": map[string]any{
			"conditions": []any{map[string]any{
				"type": "Accepted", "status": "True",
				"observedGeneration": int64(2),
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
				backupStorage("analytics", "s3-main", "s3"),
				backupStorage("analytics", "gcs", "gcs"),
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

func TestBuildSolutionPlanBlocksMissingExistingRequirement(t *testing.T) {
	existing := backupStorage("analytics", "s3-main", "s3")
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
			name:      "selection disappeared",
			selection: "resource:BackupStorage:analytics:deleted",
			resources: solutionResources{backupStorages: []unstructured.Unstructured{existing}},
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

func TestDiscoverRequirementCandidatesTreatsListedBackupStorageAsReady(t *testing.T) {
	index := solutionTestIndex()
	candidates := discoverRequirementCandidates(
		index,
		index.Solutions[0].Requirements[0],
		solutionResources{backupStorages: []unstructured.Unstructured{
			backupStorage("analytics", "s3-main", "s3"),
		}},
	)
	require.Len(t, candidates, 1)
	assert.True(t, candidates[0].Ready)
	assert.Empty(t, candidates[0].Message)
}

func TestDiscoverRequirementCandidatesSupportsVersionedBackupStorageShapes(t *testing.T) {
	index := solutionTestIndex()
	requirement := index.Solutions[0].Requirements[0]
	legacy := backupStorageClassRef("analytics", "legacy-s3", "s3")
	rejected := backupStorageClassRef("analytics", "rejected-s3", "s3")
	rejected.Object["status"].(map[string]any)["conditions"].([]any)[0].(map[string]any)["status"] = "False"
	stale := backupStorageClassRef("analytics", "stale-s3", "s3")
	stale.Object["status"].(map[string]any)["conditions"].([]any)[0].(map[string]any)["observedGeneration"] = int64(1)

	candidates := discoverRequirementCandidates(
		index,
		requirement,
		solutionResources{backupStorages: []unstructured.Unstructured{
			backupStorage("analytics", "current-s3", "s3"),
			legacy,
			rejected,
			stale,
			backupStorage("analytics", "gcs", "gcs"),
		}},
	)
	require.Len(t, candidates, 4)
	assert.True(t, candidates[0].Ready)
	assert.Equal(t, "resource:BackupStorage:analytics:current-s3", candidates[0].Selection)
	assert.True(t, candidates[1].Ready)
	assert.Equal(t, "resource:BackupStorage:analytics:legacy-s3", candidates[1].Selection)
	assert.False(t, candidates[2].Ready)
	assert.Equal(t, "resource:BackupStorage:analytics:rejected-s3", candidates[2].Selection)
	assert.False(t, candidates[3].Ready)
	assert.Equal(t, "resource:BackupStorage:analytics:stale-s3", candidates[3].Selection)
}

func TestBuildSolutionPlanBlocksComponentsWithCrossNamespacePrerequisites(t *testing.T) {
	index := solutionTestIndex()
	index.Extensions[0].Provider = map[string]any{
		"providerName":     "provider-storage",
		"supportedEngines": []any{"postgresql"},
	}
	index.Solutions[0].Requirements = append(index.Solutions[0].Requirements, solutionRequirement{
		ID:           "postgres-catalog",
		DisplayName:  "PostgreSQL catalog",
		Capability:   "postgresql.instance",
		ResourceKind: "Instance",
	})
	index.Solutions[0].Components[1].Requires = []string{"postgres-catalog", "object-storage"}

	plan, err := buildSolutionPlan(
		t.Context(),
		index,
		solutionPlanRequest{
			Solution: "analytics",
			Requirements: map[string]string{
				"postgres-catalog": "resource:Instance:catalog:postgres",
				"object-storage":   "resource:BackupStorage:warehouse:s3",
			},
		},
		nil,
		nil,
		solutionResources{
			instances: []unstructured.Unstructured{{
				Object: map[string]any{
					"metadata": map[string]any{
						"namespace": "catalog", "name": "postgres", "generation": int64(1),
					},
					"spec": map[string]any{
						"providerRef": map[string]any{"name": "provider-storage"},
					},
					"status": map[string]any{
						"phase": "Provisioned", "observedGeneration": int64(1),
					},
				},
			}},
			backupStorages: []unstructured.Unstructured{
				backupStorage("warehouse", "s3", "s3"),
			},
		},
		testVersionResolver,
	)
	require.NoError(t, err)
	require.NotEmpty(t, plan.Blockers)
	component := plan.Steps[len(plan.Steps)-2]
	assert.Equal(t, "engine", component.ID)
	assert.Equal(t, "blocked", component.Status)
	assert.Contains(t, component.Message, "must be in the same namespace")
	assert.Contains(t, component.Message, "catalog, warehouse")
}

func TestDiscoverRequirementCandidatesMatchesInstancesOfPreRenameProviders(t *testing.T) {
	index := solutionTestIndex()
	index.Extensions[0].Provider = map[string]any{
		"providerName":     "storage",
		"supportedEngines": []any{"postgresql"},
	}
	requirement := solutionRequirement{
		Capability: "postgresql.instance", ResourceKind: "Instance",
	}
	instance := func(name, provider string) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"namespace": "data", "name": name},
			"spec":     map[string]any{"providerRef": map[string]any{"name": provider}},
			"status":   map[string]any{"phase": "Provisioned"},
		}}
	}
	resources := solutionResources{instances: []unstructured.Unstructured{
		instance("new", "storage"),
		instance("old", "provider-storage"),
		instance("other", "everest-storage"),
	}}

	candidates := discoverRequirementCandidates(index, requirement, resources)
	require.Len(t, candidates, 2)
	assert.Equal(t, "resource:Instance:data:new", candidates[0].Selection)
	assert.Equal(t, "resource:Instance:data:old", candidates[1].Selection)
}

func TestExtensionInstalledMatchesPreRenameProviders(t *testing.T) {
	target := installTarget{Type: "provider", Name: "percona-postgresql", ProviderName: "percona-postgresql"}
	assert.True(t, extensionInstalled([]installedExtension{{Type: "provider", Name: "percona-postgresql"}}, target))
	assert.True(t, extensionInstalled([]installedExtension{{Type: "provider", Name: "provider-percona-postgresql"}}, target))
	assert.False(t, extensionInstalled([]installedExtension{{Type: "provider", Name: "everest-percona-postgresql"}}, target))
	assert.False(t, extensionInstalled([]installedExtension{{Type: "plugin", Name: "provider-percona-postgresql"}}, target))

	plugin := installTarget{Type: "plugin", Name: "audit"}
	assert.False(t, extensionInstalled([]installedExtension{{Type: "plugin", Name: "provider-audit"}}, plugin))
}
