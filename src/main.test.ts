import React from 'react';
import { beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render, screen, within } from '@testing-library/react';
import type { PluginRouteProps } from '@openeverest/plugin-sdk';
import register from './main';
import {
  blockedCompat,
  corootIntegration,
  futureTypeEntry,
  pluginEntry,
  pmmIntegration,
  prometheusIntegration,
  providerEntry,
} from './__fixtures__/catalog';

const catalog = {
  extensions: [
    pluginEntry,
    providerEntry,
    pmmIntegration,
    prometheusIntegration,
    corootIntegration,
    futureTypeEntry,
  ],
  solutions: [
    {
      name: 'analytics',
      displayName: 'Analytics Stack',
      description: 'A reusable multi-extension analytics solution.',
      requirements: [
        {
          id: 'object-storage',
          displayName: 'S3 object storage',
          capability: 'object-storage.s3',
          satisfiers: [
            {
              extensionRef: { type: 'provider', name: 'provider-percona-server-mongodb' },
            },
          ],
        },
      ],
      components: [
        {
          id: 'engine',
          displayName: 'Analytics engine',
          extensionRef: { type: 'provider', name: 'provider-percona-server-mongodb' },
        },
      ],
    },
  ],
};

const jsonResponse = (body: unknown) =>
  new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } });

const responses = (
  compatibility: unknown,
  overrides: Record<string, unknown> = {},
): Record<string, unknown> => ({
  '/api/catalog': catalog,
  '/api/compatibility': compatibility,
  ...overrides,
});

function registerHubPage(
  compatibility: unknown = {},
  overrides: Record<string, unknown> = {},
): React.ComponentType<PluginRouteProps> {
  let routeComponent: React.ComponentType<PluginRouteProps> | undefined;
  register({
    React,
    registerExtension: (extension) => {
      if (extension.type === 'route') routeComponent = extension.component;
    },
    fetch: async (path) =>
      jsonResponse(responses(compatibility, overrides)[path] ?? { items: [] }),
    basePath: '/v1/clusters/test/plugins/plugin-hub',
    cssNonce: '',
    hostVersion: 'test',
    uiContractVersion: 'test',
  });
  if (!routeComponent) throw new Error('plugin-hub did not register a route');
  return routeComponent;
}

const renderHub = (
  subPath: string,
  compatibility?: unknown,
  overrides?: Record<string, unknown>,
) =>
  render(
    React.createElement(registerHubPage(compatibility, overrides), {
      pluginName: 'plugin-hub',
      subPath,
    }),
  );

beforeEach(() => {
  window.history.replaceState(null, '', '/plugins/plugin-hub');
});

describe('Hub page with integrations', () => {
  it('shows a reusable solution and its install plan', async () => {
    renderHub('');
    fireEvent.click(await screen.findByTestId('plugin-hub-solution-analytics'));
    expect(await screen.findByText('Requirements')).toBeTruthy();
    expect(screen.getByText('object-storage.s3')).toBeTruthy();
    expect(screen.getByText('Install plan')).toBeTruthy();
  }, 15000);

  it('uses the backend solution plan for install actions', async () => {
    renderHub('', {}, {
      '/api/installer': { enabled: true, canInstall: true },
      '/api/solutions/plan': {
        solution: 'analytics',
        steps: [
          {
            id: 'object-storage',
            kind: 'requirement',
            displayName: 'S3 object storage',
            status: 'existing',
          },
          {
            id: 'engine',
            kind: 'component',
            displayName: 'Analytics engine',
            extension: {
              type: 'provider',
              name: 'provider-percona-server-mongodb',
            },
            status: 'upgrade',
            action: 'upgrade',
            version: '1.2.0',
            currentVersion: '1.1.0',
          },
        ],
      },
    });
    fireEvent.click(await screen.findByTestId('plugin-hub-solution-analytics'));
    expect(await screen.findByText('Upgrade')).toBeTruthy();
    expect(screen.getByText('Apply 1 plan action')).toBeTruthy();
  }, 15000);

  it('shows discovered prerequisite candidates and the selected identity', async () => {
    renderHub('', {}, {
      '/api/installer': { enabled: true, canInstall: true },
      '/api/solutions/plan': {
        solution: 'analytics',
        steps: [
          {
            id: 'object-storage',
            kind: 'requirement',
            displayName: 'S3 object storage',
            status: 'existing',
            resource: {
              selection: 'resource:BackupStorage:data:s3-main',
              kind: 'BackupStorage',
              namespace: 'data',
              name: 's3-main',
              ready: true,
            },
            candidates: [
              {
                selection: 'resource:BackupStorage:data:s3-main',
                kind: 'BackupStorage',
                namespace: 'data',
                name: 's3-main',
                ready: true,
              },
              {
                selection: 'resource:BackupStorage:data:s3-secondary',
                kind: 'BackupStorage',
                namespace: 'data',
                name: 's3-secondary',
                ready: true,
              },
            ],
          },
          {
            id: 'engine',
            kind: 'component',
            displayName: 'Analytics engine',
            status: 'blocked',
            message: 'release belongs to another chart; manage it with helm directly',
          },
        ],
      },
    });
    fireEvent.click(await screen.findByTestId('plugin-hub-solution-analytics'));
    expect(await screen.findByText('BackupStorage data/s3-main')).toBeTruthy();
    expect(screen.getByText('BackupStorage data/s3-secondary')).toBeTruthy();
    expect(screen.getByText('Using BackupStorage data/s3-main')).toBeTruthy();
    expect(screen.getByTestId('plugin-hub-install-solution')).toHaveProperty('disabled', true);
  }, 15000);

  it('shows an Integrations tab with its count', async () => {
    renderHub('');
    await screen.findByText('Prometheus');
    expect(screen.getByTestId('plugin-hub-tab-integration').textContent).toBe('Integrations (3)');
    expect(screen.getByTestId('plugin-hub-tab-all').textContent).toBe('All (6)');
  });

  it('lists only integrations under /integrations', async () => {
    renderHub('integrations');
    expect(await screen.findByText('Prometheus')).toBeTruthy();
    expect(screen.getByText('PMM')).toBeTruthy();
    expect(screen.getByText('Coroot')).toBeTruthy();
    expect(screen.queryByText('Plugin Hub')).toBeNull();
    expect(screen.queryByText('Percona Server for MongoDB')).toBeNull();
  });

  it('navigates to the integrations list when the tab is clicked', async () => {
    renderHub('');
    fireEvent.click(await screen.findByTestId('plugin-hub-tab-integration'));
    expect(window.location.pathname).toBe('/plugins/plugin-hub/integrations');
  });

  it('opens an integration drawer at its deep link from a row click', async () => {
    renderHub('integrations');
    fireEvent.click(await screen.findByText('Coroot'));
    expect(window.location.pathname).toBe('/plugins/plugin-hub/integrations/monitoring-coroot');
  });

  it('renders the drawer for an integration deep link', async () => {
    renderHub('integrations/monitoring-prometheus');
    const details = within(await screen.findByTestId('plugin-hub-integration-details'));
    expect(details.getByText('Runs its own controller')).toBeTruthy();
  });

  it('shows an integration-specific not-found drawer for unknown names', async () => {
    renderHub('integrations/monitoring-missing');
    expect(await screen.findByText('Integration not found')).toBeTruthy();
    expect(screen.getByText('Browse integrations')).toBeTruthy();
  });

  it('keeps entries of unknown types listed but inert', async () => {
    renderHub('');
    fireEvent.click(await screen.findByText('Something New'));
    expect(window.location.pathname).toBe('/plugins/plugin-hub');
  });
});

describe('Hub page compatibility', () => {
  it('refuses one-click actions when Helm release ownership is ambiguous', async () => {
    renderHub('integrations/monitoring-pmm', {}, {
      '/api/installer': {
        enabled: true,
        canInstall: true,
        releases: {
          'integration:monitoring-pmm': {
            release: 'monitoring-pmm',
            namespace: 'everest-system',
            status: 'deployed',
            chartVersion: '0.1.0',
            ownershipConflict:
              'release everest-system/monitoring-pmm contains chart "unrelated"; manage it with helm directly',
          },
        },
      },
    });
    expect(await screen.findByText(/contains chart "unrelated"/)).toBeTruthy();
    expect(screen.queryByTestId('plugin-hub-install-now')).toBeNull();
    expect(screen.getByTestId('plugin-hub-ownership-conflict')).toBeTruthy();
  });

  it('marks entries no release of which works with the cluster', async () => {
    renderHub('integrations', {
      coreVersion: '2.1.0',
      extensions: {
        'integration:monitoring-pmm': {
          ...blockedCompat,
          head: '0.1.0',
          releases: [{ ...blockedCompat.releases[0], version: '0.1.0' }],
        },
      },
    });
    const chip = await screen.findByTestId('plugin-hub-row-incompatible');
    expect(chip.textContent).toBe('No release supports OpenEverest 2.1.0 yet');
    expect(chip.getAttribute('title')).toBe(
      'No release of PMM supports OpenEverest 2.1.0 yet. PMM 0.1.0 needs OpenEverest 2.2.0 or later.'
    );
    expect(screen.getAllByTestId('plugin-hub-row-incompatible')).toHaveLength(1);
  });

  it('shows the compatibility of the offered release in the drawer', async () => {
    renderHub('integrations/monitoring-pmm', {
      coreVersion: '2.1.0',
      extensions: {
        'integration:monitoring-pmm': {
          channel: 'stable',
          head: '0.1.0',
          recommended: '0.1.0',
          releases: [
            {
              version: '0.1.0',
              status: 'True',
              reason: 'Supported',
              message: 'works with this version of OpenEverest',
            },
          ],
        },
      },
    });
    expect((await screen.findByTestId('plugin-hub-compatibility')).textContent).toBe(
      'Compatibility: Works with this OpenEverest (2.1.0)'
    );
  });
});

describe('Hub page install status', () => {
  it('matches installed providers on their Provider name', async () => {
    renderHub('providers', {}, {
      '/api/catalog': {
        extensions: [
          {
            name: 'percona-postgresql',
            type: 'provider',
            displayName: 'Percona PostgreSQL',
            provider: { providerName: 'provider-percona-postgresql' },
          },
          { name: 'valkey', type: 'provider', displayName: 'Valkey' },
        ],
      },
      '/api/installed': {
        items: [{ name: 'provider-percona-postgresql', type: 'provider', version: '0.2.0' }],
      },
    });
    expect(await screen.findByText(/2 available · 1 installed/)).toBeTruthy();
  });

  it('matches providers still running under their pre-rename Provider name', async () => {
    const renamed = (name: string) => ({
      name,
      type: 'provider',
      displayName: name,
      provider: { providerName: name },
      artifacts: {
        chart: { defaultChannel: 'stable', channels: { stable: { ref: `oci://x/${name}`, version: '0.3.0' } } },
      },
    });
    renderHub('providers', {}, {
      '/api/catalog': {
        extensions: [renamed('percona-postgresql'), renamed('cassandra'), renamed('seaweedfs')],
      },
      '/api/installed': {
        items: [
          { name: 'provider-percona-postgresql', type: 'provider', version: '0.2.0' },
          // Mid-upgrade: the old Provider is still there next to the new one.
          { name: 'provider-cassandra', type: 'provider', version: '0.2.0' },
          { name: 'cassandra', type: 'provider', version: '0.3.0' },
          { name: 'everest-seaweedfs', type: 'provider', version: '0.2.0' },
        ],
      },
    });
    expect(await screen.findByText(/3 available · 2 installed/)).toBeTruthy();
    expect(screen.getByText('Update available · 0.2.0 → 0.3.0')).toBeTruthy();
    expect(screen.getByText('Installed · 0.3.0')).toBeTruthy();
  });
});
