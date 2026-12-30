// Frontend bundle for the OpenEverest plugin-hub.
//
// Registers a sidebar entry and a dedicated route that renders the Hub
// browser — a searchable, filterable list of available and installed
// extensions. The catalog is pulled from the plugin's Go backend
// (/api/catalog) and install status is loaded separately (/api/installed) so
// a slow or failing everest API never blocks the catalog from rendering. Which
// releases work with the OpenEverest in the cluster (/api/compatibility) is
// loaded separately too.
//
// The runtime contract follows the openeverest/generic-plugin-template
// pattern: React and the host-authenticated fetch are injected via the
// `register(api)` call (see runtime.ts). The UI uses the plugin's own pinned
// MUI, themed by @openeverest/plugin-theme from the host's `--openeverest-*` CSS
// variables, so host MUI upgrades don't affect it.
import type {
  PluginRegisterFn,
  PluginApi,
  PluginRouteProps,
} from '@openeverest/plugin-sdk';

import { React, h, initRuntime, cssNonce } from './runtime';
import { sx } from './styles';
import { PluginThemeProvider } from '@openeverest/plugin-theme';
import {
  Box,
  Typography,
  Button,
  Link,
  Alert,
  Table,
  TableHead,
  TableBody,
  TableRow,
  TableCell,
  TableContainer,
  Paper,
} from '@mui/material';
import {
  fetchCatalog,
  fetchCompatibility,
  fetchInstalled,
  fetchInstallerStatus,
  installedKey,
  installedName,
} from './data';
import { countEntries, matchesFilter } from './catalog';
import {
  drawerReturnPath,
  entryPath,
  isEntryType,
  listPath,
  navigateHub,
  parseHubPath,
} from './routing';
import type { ListType } from './routing';
import { Toolbar } from './components/Toolbar';
import { Row } from './components/Row';
import { Drawer } from './components/Drawer';
import { MissingEntryDrawer } from './components/MissingEntryDrawer';
import { NotFoundPage } from './components/NotFoundPage';
import { Solutions } from './components/Solutions';
import type {
  CatalogEntry,
  CompatibilityResponse,
  FilterState,
  InstalledItem,
  InstallerAction,
  InstallerStatus,
  ReleaseInfo,
  SummaryResponse,
} from './types';

const DEFAULT_PLUGIN_NAME = 'plugin-hub';

// Opening a drawer pins the list it was opened from; a deep link has no such
// origin, so the list falls back to the entry's own type.
function backgroundListType(entryType: ListType): ListType {
  const returnTo = drawerReturnPath();
  if (returnTo === null) return entryType;
  const origin = parseHubPath(returnTo);
  return origin.kind === 'list' ? origin.type : entryType;
}

// ---------------------------------------------------------------------------
// Page
// ---------------------------------------------------------------------------

const HubPage = (props: PluginRouteProps): any => {
  const pluginName = props.pluginName || DEFAULT_PLUGIN_NAME;
  const route = parseHubPath(props.subPath);
  const [data, setData] = React.useState<SummaryResponse | null>(null);
  const [installedMap, setInstalledMap] = React.useState<Map<string, InstalledItem> | null>(null);
  const [installedError, setInstalledError] = React.useState<string | null>(null);
  const [installer, setInstaller] = React.useState<InstallerStatus | null>(null);
  const [compat, setCompat] = React.useState<CompatibilityResponse | null>(null);
  const [installerNotice, setInstallerNotice] = React.useState<{
    key: string;
    message: string;
  } | null>(null);
  const [error, setError] = React.useState<string | null>(null);
  const [loading, setLoading] = React.useState<boolean>(true);
  const [localFilter, setLocalFilter] = React.useState<Omit<FilterState, 'type'>>({
    query: '',
    installedOnly: false,
    hideGated: false,
  });

  const loadInstalled = React.useCallback(() => {
    // Install status is loaded independently so a slow or failing everest API
    // never blocks the catalog. Labels fill in once this resolves.
    setInstalledError(null);
    fetchInstalled()
      .then((res) => {
        const map = new Map<string, InstalledItem>();
        for (const item of res.items ?? []) {
          if (item?.name) map.set(installedKey(item.type, item.name), item);
        }
        setInstalledMap(map);
        if (res.error) setInstalledError(res.error);
      })
      .catch((err: Error) => {
        setInstalledMap(new Map());
        setInstalledError(err.message);
      });
    fetchInstallerStatus().then(setInstaller);
  }, []);

  const load = React.useCallback(() => {
    setLoading(true);
    setError(null);
    // Catalog is the fast, cached call — it gates the initial paint.
    fetchCatalog()
      .then(setData)
      .catch((err: Error) => setError(err.message))
      .finally(() => setLoading(false));
    setInstalledMap(null);
    loadInstalled();
    fetchCompatibility().then(setCompat);
  }, [loadInstalled]);

  React.useEffect(() => {
    load();
  }, [load]);

  const onInstallerDone = (
    entry: CatalogEntry,
    action: InstallerAction | 'uninstall' | 'self-update',
    release: ReleaseInfo
  ) => {
    const target = `${release.namespace}/${release.release}`;
    const pluginHint =
      entry.type === 'plugin'
        ? action === 'uninstall'
          ? ' Reload the page to remove the plugin UI.'
          : ' Reload the page to load the plugin UI.'
        : '';
    const message =
      action === 'self-update'
        ? `Updating plugin-hub to ${release.appVersion} in ${target}. The hub restarts once it is ready; reload the page then.`
        : action === 'uninstall'
        ? `Uninstalled ${target}.${pluginHint}`
        : `${action === 'upgrade' ? 'Upgraded' : 'Installed'} ${target} to ${release.chartVersion} (Helm: ${release.status}).${pluginHint}`;
    setInstallerNotice({ key: installedKey(entry.type, entry.name), message });
    loadInstalled();
  };

  const installedLoading = installedMap === null;
  const entries = React.useMemo(() => {
    const raw = data?.extensions ?? [];
    return raw.map((e) => {
      const key = installedKey(e.type, e.name);
      const entryCompat = compat?.extensions?.[key];
      const checked: CatalogEntry = entryCompat
        ? { ...e, compat: { ...entryCompat, coreVersion: compat?.coreVersion } }
        : e;
      if (!installedMap) return checked;
      const installed = installedMap.get(installedKey(e.type, installedName(e)));
      const release = installer?.releases?.[key];
      const runningVersion =
        key === installer?.self ? installer?.selfUpdate?.version : undefined;
      return {
        ...checked,
        installed: !!installed || !!release,
        installedVersion: installed?.version || e.installedVersion,
        release,
        ...(runningVersion ? { runningVersion } : {}),
      };
    });
  }, [data, installedMap, installer, compat]);
  const listType: ListType =
    route.kind === 'list'
      ? route.type
      : route.kind === 'entry'
      ? backgroundListType(route.type)
      : 'all';
  const filter: FilterState = { ...localFilter, type: listType };
  const filtered = entries.filter((e) => matchesFilter(e, filter));
  const counts = countEntries(entries);

  const onFilterChange = ({ type, ...rest }: FilterState) => {
    setLocalFilter(rest);
    if (type !== listType) navigateHub(pluginName, listPath(type));
  };
  const openEntry = (entry: CatalogEntry) => {
    if (!isEntryType(entry.type)) return;
    navigateHub(pluginName, entryPath(entry.type, entry.name), {
      returnTo: listPath(listType),
    });
  };
  const closeDrawer = () => {
    if (drawerReturnPath() !== null) {
      window.history.back();
    } else {
      navigateHub(pluginName, listPath(listType), { replace: true });
    }
  };
  const goHome = () => navigateHub(pluginName, listPath('all'));

  // Wait for the catalog before resolving a deep-linked entry so a slow load
  // isn't mistaken for a missing entry.
  const renderEntryDrawer = (): any => {
    if (route.kind !== 'entry' || !data) return null;
    const entry = entries.find((e) => e.type === route.type && e.name === route.name);
    if (!entry) {
      return h(MissingEntryDrawer, { type: route.type, name: route.name, onClose: closeDrawer });
    }
    const noticeKey = installedKey(entry.type, entry.name);
    return h(Drawer, {
      entry,
      installer,
      notice: installerNotice?.key === noticeKey ? installerNotice.message : null,
      onInstallerDone,
      onClose: closeDrawer,
    });
  };

  return h(
    PluginThemeProvider,
    { cacheKey: 'plugin-hub', nonce: cssNonce },
    h(
      Box,
      { sx: sx.page, 'data-testid': 'plugin-hub-root' },
      h(
        Box,
        { sx: sx.headerRow },
        h(
          Box,
          null,
          h(Typography, { variant: 'h5', sx: { fontWeight: 600 } }, 'The Hub'),
          h(
            Typography,
            { variant: 'body2', sx: sx.subtitle },
            `Browse OpenEverest plugins, providers and integrations. ${counts.total} available · ${
              installedLoading ? 'checking installed…' : `${counts.installed} installed`
            }.`
          )
        ),
        h(
          Box,
          { sx: sx.headerActions },
          h(
            Button,
            {
              variant: 'contained',
              size: 'small',
              sx: sx.primaryAction,
              'data-testid': 'plugin-hub-add-extension',
              href: 'https://github.com/openeverest/hub',
              target: '_blank',
              rel: 'noopener noreferrer',
            },
            'Add extension'
          ),
          h(
            Link,
            {
              href: 'https://github.com/openeverest/openeverest/issues/',
              target: '_blank',
              rel: 'noopener noreferrer',
              variant: 'caption',
            },
            'Need other tech? →'
          )
        )
      ),

      route.kind === 'not-found'
        ? h(NotFoundPage, { onBack: goHome })
        : h(
            React.Fragment,
            null,
            error
              ? h(
                  Alert,
                  { severity: 'error', sx: { mb: 2 } },
                  `Failed to load catalog: ${error}`
                )
              : null,
            data?.stale
              ? h(
                  Alert,
                  { severity: 'warning', sx: { mb: 2 } },
                  'Showing cached catalog — upstream hub index is currently unreachable.'
                )
              : null,
            installedError
              ? h(
                  Alert,
                  { severity: 'warning', sx: { mb: 2 } },
                  `Could not load installed extensions: ${installedError}. Showing catalog without install status.`
                )
              : null,

            h(Solutions, {
              solutions: data?.solutions ?? [],
              entries,
              installer,
              onDone: loadInstalled,
            }),

            h(Toolbar, { filter, counts, onChange: onFilterChange }),

            loading && !data
              ? h(Box, { sx: sx.empty }, 'Loading catalog…')
              : filtered.length === 0
              ? h(
                  Box,
                  { sx: sx.empty },
                  entries.length === 0
                    ? 'No extensions in the catalog.'
                    : 'No extensions match the current filters.'
                )
              : h(
                  TableContainer,
                  { component: Paper, variant: 'outlined' },
                  h(
                    Table,
                    { size: 'small' },
                    h(
                      TableHead,
                      null,
                      h(
                        TableRow,
                        null,
                        h(TableCell, { sx: { width: 40 } }, ''),
                        h(TableCell, null, 'Name'),
                        h(TableCell, null, 'Type'),
                        h(TableCell, null, 'Version'),
                        h(TableCell, null, 'Categories'),
                        h(TableCell, null, 'Maturity')
                      )
                    ),
                    h(
                      TableBody,
                      null,
                      ...filtered.map((entry) => Row({ entry, onSelect: openEntry }))
                    )
                  )
                ),

            renderEntryDrawer()
          )
    )
  );
};

// ---------------------------------------------------------------------------
// Plugin registration
// ---------------------------------------------------------------------------

const register: PluginRegisterFn = (api: PluginApi) => {
  initRuntime(api);

  api.registerExtension({
    type: 'sidebarItem',
    label: 'Plugin Hub',
  });

  api.registerExtension({
    type: 'route',
    label: 'Plugin Hub',
    component: HubPage,
  });
};

export default register;
