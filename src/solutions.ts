import type {
  CatalogEntry,
  CatalogSolution,
  InstallerAction,
  SolutionExtensionRef,
  SolutionPlanResource,
} from './types';
import { currentVersion, isVersionOutdated, offeredVersion } from './catalog';
import { installedKey } from './data';

export interface SolutionSelections {
  requirements: Record<string, string>;
  components: Record<string, boolean>;
}

export interface SolutionPlanItem {
  id: string;
  displayName: string;
  description?: string;
  kind: 'requirement' | 'component';
  extensionRef: SolutionExtensionRef | null;
  entry?: CatalogEntry;
  action: InstallerAction | null;
  installed: boolean;
  missing: boolean;
  optional: boolean;
  duplicate: boolean;
  status?: string;
  version?: string;
  message?: string;
  resource?: SolutionPlanResource;
  candidates?: SolutionPlanResource[];
}

export const EXISTING_REQUIREMENT = 'existing';

function refKey(ref: SolutionExtensionRef): string {
  return installedKey(ref.type, ref.name);
}

export function defaultSolutionSelections(solution: CatalogSolution): SolutionSelections {
  const requirements: Record<string, string> = {};
  for (const requirement of solution.requirements) {
    const selected = requirement.satisfiers.find((s) => s.default);
    requirements[requirement.id] = selected
      ? refKey(selected.extensionRef)
      : EXISTING_REQUIREMENT;
  }
  const components: Record<string, boolean> = {};
  for (const component of solution.components) {
    components[component.id] = component.role !== 'optional';
  }
  const selections = { requirements, components };
  for (const component of solution.components) {
    if (components[component.id]) selectComponentDependencies(solution, selections, component.id);
  }
  return selections;
}

function selectComponentDependencies(
  solution: CatalogSolution,
  selections: SolutionSelections,
  componentID: string,
): void {
  const component = solution.components.find((candidate) => candidate.id === componentID);
  for (const dependency of component?.dependsOn ?? []) {
    if (selections.components[dependency]) continue;
    selections.components[dependency] = true;
    selectComponentDependencies(solution, selections, dependency);
  }
}

export function setSolutionComponentSelection(
  solution: CatalogSolution,
  selections: SolutionSelections,
  componentID: string,
  selected: boolean,
): SolutionSelections {
  const next = {
    requirements: { ...selections.requirements },
    components: { ...selections.components, [componentID]: selected },
  };
  if (selected) selectComponentDependencies(solution, next, componentID);
  return next;
}

function componentOrder(solution: CatalogSolution): typeof solution.components {
  const byID = new Map(solution.components.map((component) => [component.id, component]));
  const ordered: typeof solution.components = [];
  const visiting = new Set<string>();
  const visited = new Set<string>();

  const visit = (id: string) => {
    if (visited.has(id)) return;
    if (visiting.has(id)) return;
    visiting.add(id);
    const component = byID.get(id);
    if (!component) return;
    for (const dependency of component.dependsOn ?? []) visit(dependency);
    visiting.delete(id);
    visited.add(id);
    ordered.push(component);
  };

  for (const component of solution.components) visit(component.id);
  return ordered;
}

function planItem(
  id: string,
  displayName: string,
  description: string | undefined,
  kind: SolutionPlanItem['kind'],
  extensionRef: SolutionExtensionRef | null,
  entries: Map<string, CatalogEntry>,
  optional: boolean,
): SolutionPlanItem {
  const entry = extensionRef ? entries.get(refKey(extensionRef)) : undefined;
  const installed = !!entry?.installed;
  const outdated = entry ? isVersionOutdated(currentVersion(entry), offeredVersion(entry)) : false;
  return {
    id,
    displayName,
    description,
    kind,
    extensionRef,
    entry,
    action: entry ? (installed ? (outdated ? 'upgrade' : null) : 'install') : null,
    installed,
    missing: !!extensionRef && !entry,
    optional,
    duplicate: false,
  };
}

export function buildSolutionPlan(
  solution: CatalogSolution,
  entries: CatalogEntry[],
  selections: SolutionSelections,
): SolutionPlanItem[] {
  const byRef = new Map(entries.map((entry) => [installedKey(entry.type, entry.name), entry]));
  const items: SolutionPlanItem[] = [];
  const selectedComponents = new Set(
    solution.components
      .filter((component) => selections.components[component.id] !== false)
      .map((component) => component.id),
  );
  const selectDependencies = () => {
    let changed = false;
    for (const component of solution.components) {
      if (!selectedComponents.has(component.id)) continue;
      for (const dependency of component.dependsOn ?? []) {
        if (!selectedComponents.has(dependency)) {
          selectedComponents.add(dependency);
          changed = true;
        }
      }
    }
    return changed;
  };
  while (selectDependencies()) {
    // Keep required dependencies even if an optional component was deselected.
  }

  for (const requirement of solution.requirements) {
    const selected = selections.requirements[requirement.id] ?? EXISTING_REQUIREMENT;
    const satisfier = requirement.satisfiers.find(
      (candidate) => refKey(candidate.extensionRef) === selected,
    );
    items.push(
      planItem(
        requirement.id,
        requirement.displayName,
        requirement.description,
        'requirement',
        satisfier?.extensionRef ?? null,
        byRef,
        false,
      ),
    );
  }

  for (const component of componentOrder(solution)) {
    if (!selectedComponents.has(component.id)) continue;
    items.push(
      planItem(
        component.id,
        component.displayName,
        component.description,
        'component',
        component.extensionRef,
        byRef,
        component.role === 'optional',
      ),
    );
  }

  const plannedRefs = new Set<string>();
  for (const item of items) {
    if (!item.action || !item.extensionRef) continue;
    const key = refKey(item.extensionRef);
    if (plannedRefs.has(key)) {
      item.action = null;
      item.duplicate = true;
    } else {
      plannedRefs.add(key);
    }
  }

  return items;
}
