import { describe, expect, it } from 'vitest';
import { findInstalled, installedKey, installedNames } from './data';
import type { CatalogEntry } from './types';

const provider = (name: string, providerName?: string): CatalogEntry =>
  ({ name, type: 'provider', provider: providerName ? { providerName } : {} }) as CatalogEntry;

describe('installedNames', () => {
  it('adds the pre-rename provider-<name> form for providers', () => {
    expect(installedNames(provider('cassandra', 'cassandra'))).toEqual(['cassandra', 'provider-cassandra']);
    expect(installedNames(provider('percona-server-mongodb'))).toEqual([
      'percona-server-mongodb',
      'provider-percona-server-mongodb',
    ]);
  });

  it('adds no older form to a name that still has the prefix', () => {
    expect(installedNames(provider('cassandra', 'provider-cassandra'))).toEqual(['provider-cassandra']);
  });

  it('gives plugins and integrations their entry name only', () => {
    expect(installedNames({ name: 'audit', type: 'plugin' } as CatalogEntry)).toEqual(['audit']);
    expect(installedNames({ name: 'pmm', type: 'integration' } as CatalogEntry)).toEqual(['pmm']);
  });
});

describe('findInstalled', () => {
  const map = (...names: string[]) => new Map(names.map((n) => [installedKey('provider', n), n]));

  it('prefers the current name while both Providers exist', () => {
    expect(findInstalled(map('provider-cassandra', 'cassandra'), provider('cassandra', 'cassandra'))).toBe('cassandra');
  });

  it('falls back to the pre-rename name', () => {
    expect(findInstalled(map('provider-cassandra'), provider('cassandra', 'cassandra'))).toBe('provider-cassandra');
  });

  it('matches no other form', () => {
    expect(findInstalled(map('everest-cassandra'), provider('cassandra', 'cassandra'))).toBeUndefined();
  });
});
