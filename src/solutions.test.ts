import { describe, expect, it } from 'vitest';
import { buildSolutionPlan, defaultSolutionSelections } from './solutions';
import type { CatalogEntry, CatalogSolution } from './types';

const solution: CatalogSolution = {
  name: 'analytics',
  displayName: 'Analytics',
  description: 'Composable analytics stack',
  requirements: [
    {
      id: 'object-storage',
      displayName: 'S3 storage',
      capability: 'object-storage.s3',
      satisfiers: [
        {
          extensionRef: { type: 'provider', name: 'seaweedfs' },
          description: 'Install storage',
        },
      ],
    },
  ],
  components: [
    {
      id: 'explorer',
      displayName: 'Explorer',
      extensionRef: { type: 'plugin', name: 'explorer' },
      dependsOn: ['engine'],
    },
    {
      id: 'engine',
      displayName: 'Engine',
      extensionRef: { type: 'provider', name: 'engine' },
      requires: ['object-storage'],
    },
  ],
};

const entries: CatalogEntry[] = [
  { name: 'seaweedfs', type: 'provider', displayName: 'SeaweedFS' },
  { name: 'engine', type: 'provider', displayName: 'Engine' },
  { name: 'explorer', type: 'plugin', displayName: 'Explorer', installed: true },
];

describe('solution plans', () => {
  it('reuses existing requirements by default and orders dependent components', () => {
    const plan = buildSolutionPlan(solution, entries, defaultSolutionSelections(solution));
    expect(plan.map((item) => item.id)).toEqual(['object-storage', 'engine', 'explorer']);
    expect(plan[0].extensionRef).toBeNull();
    expect(plan[1].action).toBe('install');
    expect(plan[2].action).toBeNull();
  });

  it('adds a selected satisfier as an ordinary extension action', () => {
    const selections = defaultSolutionSelections(solution);
    selections.requirements['object-storage'] = 'provider:seaweedfs';
    const plan = buildSolutionPlan(solution, entries, selections);
    expect(plan.map((item) => item.id)).toEqual(['object-storage', 'engine', 'explorer']);
    expect(plan.map((item) => item.action)).toEqual(['install', 'install', null]);
  });

  it('marks missing catalog references as blockers', () => {
    const plan = buildSolutionPlan(solution, entries.slice(1), {
      ...defaultSolutionSelections(solution),
      requirements: { 'object-storage': 'provider:seaweedfs' },
    });
    expect(plan[0].missing).toBe(true);
  });

  it('deduplicates an extension used as both requirement and component', () => {
    const repeated: CatalogSolution = {
      ...solution,
      components: [
        ...solution.components,
        {
          id: 'storage',
          displayName: 'Storage provider',
          extensionRef: { type: 'provider', name: 'seaweedfs' },
        },
      ],
    };
    const selections = defaultSolutionSelections(repeated);
    selections.requirements['object-storage'] = 'provider:seaweedfs';
    const plan = buildSolutionPlan(repeated, entries, selections);
    expect(plan.filter((item) => item.action === 'install')).toHaveLength(2);
    expect(plan.find((item) => item.id === 'storage')?.duplicate).toBe(true);
  });

  it('keeps dependencies of a selected component in the plan', () => {
    const optionalDependency: CatalogSolution = {
      ...solution,
      components: solution.components.map((component) =>
        component.id === 'engine' ? { ...component, role: 'optional' } : component,
      ),
    };
    const selections = defaultSolutionSelections(optionalDependency);
    selections.components.engine = false;
    const plan = buildSolutionPlan(optionalDependency, entries, selections);
    expect(plan.map((item) => item.id)).toContain('engine');
  });
});
