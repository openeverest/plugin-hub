// Data loading. Catalog and installed state are fetched separately so a slow
// or failing everest API never blocks the catalog from rendering.
import { pluginFetch } from './runtime';
import type {
  CatalogEntry,
  CompatibilityResponse,
  ExtensionType,
  InstalledResponse,
  InstallerAction,
  InstallerActionOptions,
  InstallerStatus,
  ReleaseInfo,
  SolutionPlanRequest,
  SolutionPlanResponse,
  SummaryResponse,
  UninstallPreflight,
} from './types';

// fetchCatalog loads the extension catalog only (no install status). This is
// the cheap, cached call the host can answer immediately, so the UI can paint
// the full list without waiting on the everest API round-trip.
export async function fetchCatalog(): Promise<SummaryResponse> {
  const res = await pluginFetch('/api/catalog');
  if (!res.ok) {
    const text = await res.text().catch(() => '');
    throw new Error(text || `HTTP ${res.status}`);
  }
  const body = (await res.json()) as SummaryResponse;
  return { ...body, stale: res.headers.get('X-Hub-Stale') === 'true' };
}

// fetchInstalled loads what is currently installed on the host. It is fetched
// separately from the catalog so a slow or failing everest API never blocks
// the catalog from rendering — install labels are applied asynchronously once
// this resolves.
export async function fetchInstalled(): Promise<InstalledResponse> {
  const res = await pluginFetch('/api/installed');
  if (!res.ok) {
    const text = await res.text().catch(() => '');
    throw new Error(text || `HTTP ${res.status}`);
  }
  return res.json();
}

export function installedKey(type: ExtensionType, name: string): string {
  return `${type}:${name}`;
}

// installedName is the name the host lists an installed catalog entry under.
// A provider is listed under its Provider CR name, which the index gives as
// provider.providerName and which can differ from the entry name (entry
// "percona-postgresql" installs Provider "provider-percona-postgresql").
// Entries without it, and plugins, are listed under the entry name.
export function installedName(entry: CatalogEntry): string {
  return (entry.type === 'provider' && entry.provider?.providerName) || entry.name;
}

// LEGACY_PROVIDER_PREFIX is the prefix Provider CRs carried before OpenEverest 2
// named them after the bare engine (openeverest/openeverest#4189).
const LEGACY_PROVIDER_PREFIX = 'provider-';

// installedNames lists the names the host may list an installed catalog entry
// under, preferred first. A provider also counts as installed under its
// pre-rename name provider-<name>: a cluster still running a release from
// before the rename has the old Provider while the index gives the new one.
// While an upgrade replaces the old Provider both exist, and the new one wins.
// The backend matches the same names (providerNames in backend/main.go).
//
// The legacy form can be dropped after GA: every provider ships the bare name
// before GA, and pre-GA installs are reinstalled rather than upgraded, so no GA
// cluster has a provider-<x> Provider.
export function installedNames(entry: CatalogEntry): string[] {
  const name = installedName(entry);
  if (entry.type !== 'provider' || name.startsWith(LEGACY_PROVIDER_PREFIX)) return [name];
  return [name, LEGACY_PROVIDER_PREFIX + name];
}

// findInstalled returns what the host lists for a catalog entry, if anything.
export function findInstalled<T>(installed: Map<string, T>, entry: CatalogEntry): T | undefined {
  for (const name of installedNames(entry)) {
    const item = installed.get(installedKey(entry.type, name));
    if (item) return item;
  }
  return undefined;
}

const INSTALLER_DISABLED: InstallerStatus = { enabled: false, canInstall: false };

// fetchInstallerStatus never rejects: any failure just hides the install
// buttons and the UI falls back to copy-paste helm commands.
export async function fetchInstallerStatus(): Promise<InstallerStatus> {
  try {
    const res = await pluginFetch('/api/installer');
    if (!res.ok) return INSTALLER_DISABLED;
    return (await res.json()) as InstallerStatus;
  } catch {
    return INSTALLER_DISABLED;
  }
}

// fetchCompatibility never rejects: without it the hub offers each channel's
// newest release, as it did before compatibility was checked.
export async function fetchCompatibility(): Promise<CompatibilityResponse> {
  try {
    const res = await pluginFetch('/api/compatibility');
    if (!res.ok) return {};
    return (await res.json()) as CompatibilityResponse;
  } catch {
    return {};
  }
}

// InstallerError carries whether the backend refused the release because it
// does not work with the cluster, which the user may then acknowledge.
export class InstallerError extends Error {
  incompatible: boolean;

  constructor(message: string, incompatible: boolean) {
    super(message);
    this.incompatible = incompatible;
  }
}

export async function runInstallerAction(
  action: InstallerAction,
  entry: CatalogEntry,
  options: InstallerActionOptions = {},
): Promise<ReleaseInfo> {
  const res = await pluginFetch(`/api/${action}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ type: entry.type, name: entry.name, ...options }),
  });
  const body = await res.json().catch(() => null);
  if (!res.ok) {
    throw new InstallerError(body?.error || `HTTP ${res.status}`, body?.incompatible === true);
  }
  return body as ReleaseInfo;
}

export async function fetchSolutionPlan(
  solution: string,
  selections: Omit<SolutionPlanRequest, 'solution'>,
): Promise<SolutionPlanResponse> {
  const res = await pluginFetch('/api/solutions/plan', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ solution, ...selections }),
  });
  const body = await res.json().catch(() => null);
  if (!res.ok) {
    throw new Error(body?.error || `HTTP ${res.status}`);
  }
  return body as SolutionPlanResponse;
}

// runSelfUpdate updates plugin-hub itself, by default to the newest release it
// can update to.
export async function runSelfUpdate(version?: string): Promise<ReleaseInfo> {
  const res = await pluginFetch('/api/self-update', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(version ? { version } : {}),
  });
  const body = await res.json().catch(() => null);
  if (!res.ok) {
    throw new Error(body?.error || `HTTP ${res.status}`);
  }
  return body as ReleaseInfo;
}

// Phrase the backend requires to uninstall a provider that still has instances.
export const UNINSTALL_CONFIRM_PHRASE = 'UNINSTALL';

export async function fetchUninstallPreflight(entry: CatalogEntry): Promise<UninstallPreflight> {
  const params = new URLSearchParams({ type: entry.type, name: entry.name });
  const res = await pluginFetch(`/api/uninstall/preflight?${params}`);
  const body = await res.json().catch(() => null);
  if (!res.ok) {
    throw new Error(body?.error || `HTTP ${res.status}`);
  }
  return body as UninstallPreflight;
}

export async function runUninstall(entry: CatalogEntry, confirm?: string): Promise<ReleaseInfo> {
  const res = await pluginFetch('/api/uninstall', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ type: entry.type, name: entry.name, confirm }),
  });
  const body = await res.json().catch(() => null);
  if (!res.ok) {
    throw new Error(body?.error || `HTTP ${res.status}`);
  }
  return body as ReleaseInfo;
}
