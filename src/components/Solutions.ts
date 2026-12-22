import { React, h } from '../runtime';
import { fetchSolutionPlan, runInstallerAction, installedKey } from '../data';
import { IconImg, resolveIconSrc } from '../icons';
import { offeredVersion } from '../catalog';
import {
  Alert,
  Box,
  Button,
  Chip,
  CircularProgress,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  Divider,
  FormControlLabel,
  Paper,
  Radio,
  RadioGroup,
  Typography,
  Checkbox,
} from '@mui/material';
import type {
  CatalogEntry,
  CatalogSolution,
  InstallerStatus,
  SolutionPlanResponse,
  SolutionPlanResource,
  SolutionRequirement,
} from '../types';
import {
  EXISTING_REQUIREMENT,
  buildSolutionPlan,
  defaultSolutionSelections,
  setSolutionComponentSelection,
  type SolutionPlanItem,
  type SolutionSelections,
} from '../solutions';

function planStatus(item: SolutionPlanItem): { label: string; color: 'default' | 'success' | 'warning' | 'error' } {
  if (item.status === 'blocked') return { label: 'Blocked', color: 'error' };
  if (item.status === 'managed' || item.status === 'ready') return { label: 'Installed', color: 'success' };
  if (item.status === 'included' || item.duplicate) return { label: 'Included above', color: 'default' };
  if (item.status === 'existing') return { label: 'Use existing', color: 'default' };
  if (item.status === 'retry')
    return { label: item.action === 'upgrade' ? 'Retry upgrade' : 'Retry install', color: 'warning' };
  if (item.kind === 'requirement' && !item.extensionRef) {
    return { label: 'Use existing', color: 'default' };
  }
  if (item.missing) return { label: 'Not in catalog', color: 'error' };
  if (!item.action && item.installed) return { label: 'Installed', color: 'success' };
  if (item.action === 'upgrade') return { label: 'Upgrade', color: 'warning' };
  return { label: 'Install', color: 'warning' };
}

function requirementChoice(
  requirement: SolutionRequirement,
  selections: SolutionSelections,
  onChange: (selections: SolutionSelections) => void,
  entries: Map<string, CatalogEntry>,
  candidates: SolutionPlanResource[],
): any {
  const selected = selections.requirements[requirement.id] ?? EXISTING_REQUIREMENT;
  return h(
    Box,
    { key: requirement.id, sx: { py: 1 } },
    h(Typography, { variant: 'subtitle2' }, requirement.displayName),
    requirement.description
      ? h(Typography, { variant: 'body2', color: 'text.secondary' }, requirement.description)
      : null,
    requirement.capability
      ? h(
          Typography,
          { variant: 'caption', sx: { color: 'text.secondary', fontFamily: 'monospace' } },
          requirement.capability,
        )
      : null,
    h(
      RadioGroup,
      {
        value: selected,
        onChange: (event: any) =>
          onChange({
            ...selections,
            requirements: {
              ...selections.requirements,
              [requirement.id]: event.target.value,
            },
          }),
      },
      h(FormControlLabel, {
        value: EXISTING_REQUIREMENT,
        control: h(Radio, { size: 'small' }),
        label: `Select an existing compatible ${requirement.resourceKind || 'resource'}`,
      }),
      ...candidates.map((candidate) =>
        h(FormControlLabel, {
          key: candidate.selection,
          value: candidate.selection,
          control: h(Radio, { size: 'small' }),
          label: `${candidate.kind} ${candidate.namespace}/${candidate.name}${
            candidate.ready ? '' : ` (not ready${candidate.message ? `: ${candidate.message}` : ''})`
          }`,
        }),
      ),
      ...requirement.satisfiers.map((satisfier) => {
        const key = installedKey(satisfier.extensionRef.type, satisfier.extensionRef.name);
        const entry = entries.get(key);
        return h(FormControlLabel, {
          key,
          value: key,
          control: h(Radio, { size: 'small' }),
          label: `${entry?.displayName || satisfier.extensionRef.name}${
            entry?.installed ? ' (already installed)' : ''
          }`,
        });
      }),
    ),
  );
}

function SolutionDialog(props: {
  solution: CatalogSolution;
  entries: CatalogEntry[];
  installer: InstallerStatus | null;
  open: boolean;
  onClose: () => void;
  onProgress: () => void;
  onDone: () => void;
}): any {
  const { solution, entries, installer, open, onClose, onProgress, onDone } = props;
  const [selections, setSelections] = React.useState<SolutionSelections>(
    () => defaultSolutionSelections(solution),
  );
  const [running, setRunning] = React.useState(false);
  const [current, setCurrent] = React.useState<string | null>(null);
  const [error, setError] = React.useState<string | null>(null);
  const [completed, setCompleted] = React.useState<string[]>([]);
  const [serverPlan, setServerPlan] = React.useState<SolutionPlanResponse | null>(null);
  const [planning, setPlanning] = React.useState(false);
  const entriesByRef = React.useMemo(
    () => new Map(entries.map((entry) => [installedKey(entry.type, entry.name), entry])),
    [entries],
  );
  const localPlan = React.useMemo(
    () => buildSolutionPlan(solution, entries, selections),
    [solution, entries, selections],
  );
  React.useEffect(() => {
    if (!installer?.canInstall) {
      setServerPlan(null);
      return;
    }
    let active = true;
    setPlanning(true);
    setError(null);
    fetchSolutionPlan(solution.name, selections)
      .then((response) => {
        if (active) setServerPlan(response);
      })
      .catch((err: Error) => {
        if (active) {
          setServerPlan(null);
          setError(err.message);
        }
      })
      .finally(() => {
        if (active) setPlanning(false);
      });
    return () => {
      active = false;
    };
  }, [solution.name, selections, installer?.canInstall, entries]);

  const plan = React.useMemo<SolutionPlanItem[]>(() => {
    if (!serverPlan || !installer?.canInstall) return localPlan;
    return serverPlan.steps.map((step) => {
      const entry = step.extension
        ? entriesByRef.get(installedKey(step.extension.type, step.extension.name))
        : undefined;
      return {
        id: step.id,
        displayName: step.displayName,
        description: step.description,
        kind: step.kind === 'requirement' ? 'requirement' : 'component',
        extensionRef: step.extension ?? null,
        entry,
        action: step.action ?? null,
        installed: step.status === 'ready' || step.status === 'managed',
        missing: step.status === 'blocked',
        optional: false,
        duplicate: step.status === 'included',
        status: step.status,
        version: step.version,
        message: step.message,
        resource: step.resource,
        candidates: step.candidates,
      };
    });
  }, [serverPlan, installer?.canInstall, localPlan, entriesByRef]);
  const actions = plan.filter(
    (item) =>
      item.action &&
      item.entry &&
      item.extensionRef &&
      !completed.includes(installedKey(item.extensionRef.type, item.extensionRef.name)),
  );
  const canRun =
    !!installer?.canInstall &&
    !!serverPlan &&
    !planning &&
    actions.length > 0 &&
    !plan.some((item) => item.missing || item.status === 'blocked');

  const run = async () => {
    setRunning(true);
    setError(null);
    try {
      for (const item of actions) {
        setCurrent(item.displayName);
        if (!item.action || !item.entry) continue;
        await runInstallerAction(item.action, item.entry, {
          ...(item.version || offeredVersion(item.entry)
            ? { version: item.version || offeredVersion(item.entry)! }
            : {}),
        });
        if (item.extensionRef) {
          setCompleted((previous) => [
            ...previous,
            installedKey(item.extensionRef!.type, item.extensionRef!.name),
          ]);
        }
        onProgress();
      }
      setCurrent(null);
      onDone();
    } catch (err) {
      setCurrent(null);
      setError((err as Error).message);
    } finally {
      setRunning(false);
    }
  };

  return h(
    Dialog,
    { open, onClose: running ? undefined : onClose, maxWidth: 'md', fullWidth: true },
    h(
      DialogTitle,
      null,
      h(Box, { sx: { display: 'flex', alignItems: 'center', gap: 1.5 } },
        h(IconImg, {
          src: resolveIconSrc(solution.icon),
          style: { width: 36, height: 36, objectFit: 'contain' },
        }),
        h(Typography, { variant: 'h6' }, solution.displayName),
      ),
    ),
    h(
      DialogContent,
      { dividers: true },
      h(Typography, { variant: 'body2', color: 'text.secondary', sx: { mb: 2 } }, solution.description),
      h(Typography, { variant: 'subtitle1', sx: { fontWeight: 600 } }, 'Requirements'),
      ...solution.requirements.map((requirement) =>
        requirementChoice(
          requirement,
          selections,
          setSelections,
          entriesByRef,
          plan.find((item) => item.id === requirement.id)?.candidates ?? [],
        ),
      ),
      h(Divider, { sx: { my: 1.5 } }),
      h(Typography, { variant: 'subtitle1', sx: { fontWeight: 600 } }, 'Components'),
      ...solution.components.map((component) =>
        {
          const requiredBySelected = solution.components.some(
            (candidate) =>
              selections.components[candidate.id] !== false &&
              (candidate.dependsOn ?? []).includes(component.id),
          );
          return h(FormControlLabel, {
          key: component.id,
          control: h(Checkbox, {
            size: 'small',
            checked: selections.components[component.id] !== false,
            disabled: component.role !== 'optional' || requiredBySelected || running,
            onChange: (event: any) =>
              setSelections(
                setSolutionComponentSelection(
                  solution,
                  selections,
                  component.id,
                  event.target.checked,
                ),
              ),
          }),
          label: h(
            Box,
            null,
            h(Typography, { variant: 'body2' }, component.displayName),
            component.description
              ? h(Typography, { variant: 'caption', color: 'text.secondary' }, component.description)
              : null,
          ),
          });
        },
      ),
      h(Divider, { sx: { my: 1.5 } }),
      h(Typography, { variant: 'subtitle1', sx: { fontWeight: 600, mb: 1 } }, 'Install plan'),
      h(
        Box,
        { sx: { display: 'flex', flexDirection: 'column', gap: 0.75 } },
        ...plan.map((item) => {
          const status = planStatus(item);
          return h(
            Paper,
            { key: item.id, variant: 'outlined', sx: { px: 1.5, py: 1 } },
            h(
              Box,
              { sx: { display: 'flex', alignItems: 'center', gap: 1 } },
              h(Typography, { variant: 'body2', sx: { flex: 1 } }, item.displayName),
              h(Chip, { label: status.label, color: status.color, size: 'small' }),
            ),
            item.extensionRef
              ? h(
                  Typography,
                  { variant: 'caption', color: 'text.secondary' },
                  `${item.extensionRef.type}:${item.extensionRef.name}`,
                )
              : null,
            item.resource
              ? h(
                  Typography,
                  { variant: 'caption', sx: { display: 'block', color: 'text.secondary' } },
                  `Using ${item.resource.kind} ${item.resource.namespace}/${item.resource.name}`,
                )
              : null,
            item.message
              ? h(
                  Typography,
                  { variant: 'caption', sx: { display: 'block', color: 'text.secondary' } },
                  item.message,
                )
              : null,
          );
        }),
      ),
      current
        ? h(Alert, { severity: 'info', sx: { mt: 2 } }, `Installing ${current}…`)
        : null,
      planning
        ? h(Alert, { severity: 'info', sx: { mt: 2 } }, 'Building the installation plan…')
        : null,
      error ? h(Alert, { severity: 'error', sx: { mt: 2, whiteSpace: 'pre-wrap' } }, error) : null,
      !installer?.canInstall
        ? h(Alert, { severity: 'info', sx: { mt: 2 } }, 'One-click installation requires the Hub installer and admin permission.')
        : null,
    ),
    h(
      DialogActions,
      null,
      h(Button, { onClick: onClose, disabled: running, color: 'inherit' }, 'Close'),
      h(
        Button,
        {
          variant: 'contained',
          disabled: running || !canRun,
          onClick: run,
          startIcon: running ? h(CircularProgress, { size: 14, color: 'inherit' }) : null,
          'data-testid': 'plugin-hub-install-solution',
        },
          running
            ? 'Applying…'
            : actions.length === 0
            ? 'Nothing to install'
            : `Apply ${actions.length} plan action${actions.length === 1 ? '' : 's'}`,
      ),
    ),
  );
}

export function Solutions(props: {
  solutions: CatalogSolution[];
  entries: CatalogEntry[];
  installer: InstallerStatus | null;
  onDone: () => void;
}): any {
  const { solutions, entries, installer, onDone } = props;
  const [selected, setSelected] = React.useState<CatalogSolution | null>(null);
  if (!solutions.length) return null;
  return h(
    Box,
    { sx: { mb: 2 }, 'data-testid': 'plugin-hub-solutions' },
    h(Typography, { variant: 'h6', sx: { mb: 1 } }, 'Solutions'),
    h(
      Box,
      { sx: { display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(260px, 1fr))', gap: 1.5 } },
      ...solutions.map((solution) =>
        h(
          Paper,
          { key: solution.name, variant: 'outlined', sx: { p: 2 } },
          h(
            Box,
            { sx: { display: 'flex', alignItems: 'center', gap: 1.25, mb: 1 } },
            h(IconImg, {
              src: resolveIconSrc(solution.icon),
              style: { width: 32, height: 32, objectFit: 'contain' },
            }),
            h(Typography, { variant: 'subtitle1', sx: { fontWeight: 600 } }, solution.displayName),
          ),
          h(Typography, { variant: 'body2', color: 'text.secondary', sx: { mb: 1.5 } }, solution.description),
          h(
            Button,
            {
              variant: 'outlined',
              size: 'small',
              onClick: () => setSelected(solution),
              'data-testid': `plugin-hub-solution-${solution.name}`,
            },
            'Review install plan',
          ),
        ),
      ),
    ),
    selected
      ? h(SolutionDialog, {
          solution: selected,
          entries,
          installer,
          open: true,
          onClose: () => setSelected(null),
          onProgress: onDone,
          onDone: () => {
            onDone();
            setSelected(null);
          },
        })
      : null,
  );
}
