import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { Link, Navigate, useSearchParams } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { Select } from '@/components/ui/Select';
import { Input } from '@/components/ui/Input';
import { Modal } from '@/components/ui/Modal';
import { ToggleSwitch } from '@/components/ui/ToggleSwitch';
import { IconCopy, IconPlus, IconRefreshCw } from '@/components/ui/icons';
import { useAuthStore, useConfigStore, useNotificationStore } from '@/stores';
import { useUnsavedChangesGuard } from '@/hooks/useUnsavedChangesGuard';
import { copyToClipboard } from '@/utils/clipboard';
import {
  accountPoolsConnection,
  classifyAccountPoolError,
  configMembershipPatch,
  poolBaseURL,
  poolConfigPatch,
  poolMemberRows,
  poolRemovalBlockers,
  removePoolFromDraft,
  samePoolDraft,
  validatePoolDraft,
  verifyPoolMembership,
  type ConfigPoolMember,
  type PoolDraft,
  type PoolMember,
  type PoolRuntime,
  type PoolSnapshot,
} from '@/services/api/accountPools';
import {
  poolSchedulingConnection,
  effectiveRulePreset,
  isBlockingSchedulingError,
  isUnconfirmedWriteFailure,
  makePolicyDraft,
  normalizePolicy,
  refreshPolicyDraft,
  draftIsDirty,
  policyIsDirty,
  candidateIsDirty,
  reconcilePublishedDraft,
  operationConfirmed,
  schedulingError,
  schedulingErrorDetail,
  samePolicy,
  validatePolicyDraftClient,
  type WorkspaceSnapshot,
  type PolicyDraft,
  type PoolPolicy,
  type PoolWorkspace,
  type PoolRevision,
  type PoolMetrics,
} from '@/services/api/poolScheduling';
import {
  ClientControls,
  PoolControls,
  PoolSettings,
  type PoolCardRuntimeStat,
} from '@/features/accountPools/PoolControls';
import { PoolMembers } from '@/features/accountPools/PoolMembers';
import { PoolRuntimeBanner } from '@/features/accountPools/PoolRuntimeBanner';
import { PolicyEditor } from './PolicyEditor';
import { RpmBadge } from './RpmBadge';
import { DecisionsPanel, ExplainPanel } from './DecisionTrace';
import styles from './PoolSchedulingPage.module.scss';

const tabs = ['schedule', 'accounts', 'records', 'experiments', 'access'] as const;
type Tab = (typeof tabs)[number];
const overviewSections = ['pools', 'members', 'access', 'settings'] as const;
type OverviewSection = (typeof overviewSections)[number];

type Review = {
  pool: string;
  kind: 'policy' | 'experiment' | 'promotions' | 'rollbacks';
  body: unknown;
  etag: string;
  id: string;
  label: string;
  trafficPercent?: number;
  targetRevision?: number;
  before?: PoolPolicy;
  after?: PoolPolicy;
};

export function PoolSchedulingPage() {
  const apiBase = useAuthStore((state) => state.apiBase);
  const managementKey = useAuthStore((state) => state.managementKey);
  const connected = useAuthStore((state) => state.connectionStatus === 'connected');
  return (
    <Workspace
      key={JSON.stringify([apiBase, managementKey, connected])}
      apiBase={apiBase}
      connected={connected}
    />
  );
}

function Workspace({ apiBase, connected }: { apiBase: string; connected: boolean }) {
  const { t } = useTranslation();
  const notify = useNotificationStore((state) => state.showNotification);
  const confirm = useNotificationStore((state) => state.showConfirmation);
  const [params, setParams] = useSearchParams();
  const id = params.get('pool') ?? '';
  const tab = tabs.includes(params.get('tab') as Tab) ? (params.get('tab') as Tab) : 'schedule';
  const overviewSection = overviewSections.includes(params.get('section') as OverviewSection)
    ? (params.get('section') as OverviewSection)
    : 'pools';

  const [connection] = useState(poolSchedulingConnection);
  const [admin] = useState(accountPoolsConnection);
  const [inventory, setInventory] = useState<PoolSnapshot>();
  const [adminDraft, setAdminDraft] = useState<PoolDraft | null>(null);
  const [adminError, setAdminError] = useState('');
  const [adminNeedsRefresh, setAdminNeedsRefresh] = useState(false);
  const [adminReview, setAdminReview] = useState(false);
  const [memberFilter, setMemberFilter] = useState('*');
  const [deletingPool, setDeletingPool] = useState<string | null>(null);
  const [assignment, setAssignment] = useState<{
    member: PoolMember | ConfigPoolMember;
    poolId: string;
  } | null>(null);
  const [addMemberOpen, setAddMemberOpen] = useState(false);
  const [addMemberSearch, setAddMemberSearch] = useState('');

  const [runtime, setRuntime] = useState<PoolRuntime | null>(null);
  const [runtimeFailed, setRuntimeFailed] = useState(false);
  const [snapshots, setSnapshots] = useState<Record<string, WorkspaceSnapshot>>({});
  const [drafts, setDrafts] = useState<Record<string, PolicyDraft>>({});
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [errorDetails, setErrorDetails] = useState<Record<string, string>>({});
  const [notices, setNotices] = useState<Record<string, string>>({});
  const [pending, setPending] = useState<Record<string, string>>({});
  const [loadingPools, setLoadingPools] = useState<Record<string, boolean>>({});
  const [loadingInventory, setLoadingInventory] = useState(false);
  const [autoRefresh, setAutoRefresh] = useState(false);
  const loading = id ? Boolean(loadingPools[id]) : loadingInventory;
  const [busy, setBusy] = useState(false);
  const [review, setReview] = useState<Review | null>(null);
  const alive = useRef(false);
  const mutation = useRef(false);
  const generation = useRef<Record<string, number>>({});
  const inventoryGen = useRef(0);
  const tabRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const overviewTabRefs = useRef<(HTMLButtonElement | null)[]>([]);

  const adminDirty = Boolean(inventory && adminDraft && !samePoolDraft(inventory.draft, adminDraft));
  const schedulingDirty = Object.values(drafts).some(draftIsDirty);
  const dirty = schedulingDirty || adminDirty;
  const snapshot = snapshots[id];
  const draft = drafts[id];
  const view = snapshot?.workspace;
  const instanceChanged = Boolean(
    view && draft && draft.instance !== (view.scheduling?.['instance-id'] ?? '')
  );
  const changed = Boolean(draft && draftIsDirty(draft));
  const conflict = Boolean(draft && snapshot && draft.base.etag !== snapshot.etag && changed);
  const currentError = errors[id] ?? '';
  const currentErrorDetail = errorDetails[id] ?? '';
  const disabled =
    !connected ||
    busy ||
    loading ||
    Boolean(pending[id]) ||
    isBlockingSchedulingError(currentError) ||
    instanceChanged ||
    conflict ||
    Boolean(view?.drift) ||
    view?.storage_writable === false;

  const adminWriteDisabled = !connected || busy || loadingInventory || adminNeedsRefresh;

  const policyFieldErrors = useMemo(
    () =>
      draft && view
        ? validatePolicyDraftClient(draft.policy, view.members, {
            isLivePolicy: true,
            currentLiveAlgorithm: view.scheduling?.['active-policy']?.selection.algorithm,
          })
        : {},
    [draft, view]
  );
  const policyErrorCount = Object.keys(policyFieldErrors).length;

  const candidateFieldErrors = useMemo(
    () => (draft && view ? validatePolicyDraftClient(draft.candidate, view.members) : {}),
    [draft, view]
  );
  const candidateErrorCount = Object.keys(candidateFieldErrors).length;

  useUnsavedChangesGuard({
    shouldBlock: ({ currentLocation, nextLocation }) =>
      (dirty || busy) && currentLocation.pathname !== nextLocation.pathname,
    dialog: {
      title: t('account_pools.discard'),
      message: t('account_pools.discard_hint'),
      confirmText: t('account_pools.discard'),
      cancelText: t('account_pools.cancel'),
    },
  });
  useEffect(() => {
    if (!dirty && !busy) return;
    const handler = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = '';
    };
    window.addEventListener('beforeunload', handler);
    return () => window.removeEventListener('beforeunload', handler);
  }, [dirty, busy]);

  const loadInventory = useCallback(
    async (preserveDraft = false): Promise<PoolSnapshot | undefined> => {
      if (!connected) return undefined;
      const req = ++inventoryGen.current;
      setLoadingInventory(true);
      setRuntimeFailed(false);
      void admin
        .runtime()
        .then((status) => {
          if (alive.current && inventoryGen.current === req) setRuntime(status);
        })
        .catch(() => {
          if (alive.current && inventoryGen.current === req) setRuntimeFailed(true);
        });
      try {
        const next = await admin.load();
        if (!alive.current || inventoryGen.current !== req) return undefined;
        setInventory(next);
        setAdminDraft((prev) => {
          if (preserveDraft && prev) return prev;
          return structuredClone(next.draft);
        });
        setAdminNeedsRefresh(false);
        setAdminError('');
        return next;
      } catch (failure) {
        if (alive.current && inventoryGen.current === req) {
          const classified = classifyAccountPoolError(failure);
          setAdminError(classified.code);
          if (classified.requiresRefresh) setAdminNeedsRefresh(true);
        }
        return undefined;
      } finally {
        if (alive.current && inventoryGen.current === req) setLoadingInventory(false);
      }
    },
    [admin, connected]
  );

  useEffect(() => {
    alive.current = true;
    if (connected) {
      void loadInventory(false);
    }
    return () => {
      alive.current = false;
      generation.current = {};
      inventoryGen.current += 1;
    };
  }, [connected, loadInventory]);

  const load = useCallback(
    async (poolID: string, reset = false, silent = false) => {
      const request = (generation.current[poolID] ?? 0) + 1;
      generation.current[poolID] = request;
      if (!silent) setLoadingPools((old) => ({ ...old, [poolID]: true }));
      try {
        const next = await connection.workspace(poolID);
        if (!alive.current || generation.current[poolID] !== request) return;
        setSnapshots((old) => ({ ...old, [poolID]: next }));
        setDrafts((old) => ({
          ...old,
          [poolID]: reset ? makePolicyDraft(next) : refreshPolicyDraft(old[poolID], next),
        }));
        if (!silent) {
          setErrors((old) => ({ ...old, [poolID]: '' }));
          setErrorDetails((old) => ({ ...old, [poolID]: '' }));
        }
        if (next.pending_operations.length)
          setPending((old) => ({ ...old, [poolID]: next.pending_operations[0].operation_id }));
        return next;
      } catch (failure) {
        if (alive.current && generation.current[poolID] === request && !silent) {
          setErrors((old) => ({ ...old, [poolID]: schedulingError(failure) }));
          setErrorDetails((old) => ({ ...old, [poolID]: schedulingErrorDetail(failure) }));
        }
      } finally {
        if (alive.current && generation.current[poolID] === request && !silent)
          setLoadingPools((old) => ({ ...old, [poolID]: false }));
      }
    },
    [connection]
  );

  useEffect(() => {
    if (id && connected) void load(id);
  }, [id, connected, load]);

  useEffect(() => {
    if (!autoRefresh || !connected || busy) return;
    const timer = window.setInterval(() => {
      if (id) void load(id, false, true);
      else void loadInventory(true);
    }, 5000);
    return () => window.clearInterval(timer);
  }, [autoRefresh, connected, busy, id, load, loadInventory]);

  const begin = () => {
    if (mutation.current) return false;
    mutation.current = true;
    setBusy(true);
    return true;
  };
  const end = () => {
    mutation.current = false;
    if (alive.current) setBusy(false);
  };

  const setPoolFailure = (poolID: string, failure: unknown) => {
    const code = schedulingError(failure);
    const detail = schedulingErrorDetail(failure);
    setErrors((old) => ({ ...old, [poolID]: code }));
    setErrorDetails((old) => ({ ...old, [poolID]: detail }));
    const message = t(`pool_scheduling.error_${code}`, {
      defaultValue: t('pool_scheduling.error_failed'),
    });
    notify(detail ? `${message} (${detail})` : message, 'error');
  };

  const stage = async (action: Omit<Review, 'pool' | 'etag' | 'id'>) => {
    if (!draft || disabled) return;
    if (action.kind === 'policy' && policyErrorCount > 0) {
      const firstKey = Object.values(policyFieldErrors)[0];
      notify(t(`pool_scheduling.${firstKey}`, { defaultValue: t('pool_scheduling.error_invalid_policy') }), 'error');
      return;
    }
    if (action.kind === 'experiment' && action.after && candidateErrorCount > 0) {
      const firstKey = Object.values(candidateFieldErrors)[0];
      notify(t(`pool_scheduling.${firstKey}`, { defaultValue: t('pool_scheduling.error_invalid_policy') }), 'error');
      return;
    }
    if (!begin()) return;
    try {
      if (action.kind === 'rollbacks' && action.targetRevision !== undefined) {
        action = {
          ...action,
          before: draft.base.workspace.suggested_policy,
          after: await connection.revision(id, action.targetRevision),
        };
      }
      const normalizedAfter = action.after ? normalizePolicy(action.after) : undefined;
      if (normalizedAfter) {
        await connection.validate(id, normalizedAfter);
        action = {
          ...action,
          after: normalizedAfter,
          body:
            action.kind === 'policy'
              ? { policy: normalizedAfter }
              : action.kind === 'experiment' &&
                  typeof action.body === 'object' &&
                  action.body !== null &&
                  'experiment' in action.body
                ? {
                    experiment: {
                      ...(action.body as { experiment: Record<string, unknown> }).experiment,
                      'candidate-policy': normalizedAfter,
                    },
                  }
                : action.body,
        };
      }
      if (alive.current) {
        setErrors((old) => ({ ...old, [id]: '' }));
        setErrorDetails((old) => ({ ...old, [id]: '' }));
        setReview({ ...action, pool: id, etag: draft.base.etag, id: crypto.randomUUID() });
      }
    } catch (failure) {
      if (alive.current) setPoolFailure(id, failure);
    } finally {
      end();
    }
  };

  const verify = async (
    poolID: string,
    operationID: string,
    publishedKind?: Review['kind']
  ) => {
    const op = await connection.operation(poolID, operationID);
    const next = await connection.workspace(poolID);
    if (!alive.current) return;
    setSnapshots((old) => ({ ...old, [poolID]: next }));
    if (operationConfirmed(op, next)) {
      setPending((old) => ({ ...old, [poolID]: '' }));
      setDrafts((old) => ({
        ...old,
        [poolID]: reconcilePublishedDraft(old[poolID], next, publishedKind),
      }));
      setNotices((old) => ({ ...old, [poolID]: op.state }));
      setErrors((old) => ({ ...old, [poolID]: '' }));
      setErrorDetails((old) => ({ ...old, [poolID]: '' }));
      useConfigStore.getState().clearCache();
      notify(t(`pool_scheduling.${op.state}`), 'success');
      void loadInventory(true);
    } else if (op.state === 'superseded') {
      setPending((old) => ({ ...old, [poolID]: '' }));
      setErrors((old) => ({ ...old, [poolID]: 'policy_conflict' }));
      setErrorDetails((old) => ({ ...old, [poolID]: '' }));
    } else if (op.state === 'failed' || op.state === 'not_committed') {
      setPending((old) => ({ ...old, [poolID]: '' }));
      setNotices((old) => ({ ...old, [poolID]: '' }));
      setErrors((old) => ({
        ...old,
        [poolID]: op.state === 'failed' ? 'policy_persist_failed' : 'policy_conflict',
      }));
    } else {
      setNotices((old) => ({ ...old, [poolID]: 'unconfirmed' }));
    }
  };

  const publish = async () => {
    if (!review || !begin()) return;
    const action = review;
    setPending((old) => ({ ...old, [action.pool]: action.id }));
    setNotices((old) => ({ ...old, [action.pool]: 'unconfirmed' }));
    try {
      await connection.publish(action.pool, action.kind, action.body, action.etag, action.id);
      await verify(action.pool, action.id, action.kind);
    } catch (failure) {
      if (alive.current) {
        if (!isUnconfirmedWriteFailure(failure)) {
          setPending((old) => ({ ...old, [action.pool]: '' }));
          setNotices((old) => ({ ...old, [action.pool]: '' }));
          setPoolFailure(action.pool, failure);
        } else {
          setNotices((old) => ({ ...old, [action.pool]: 'unconfirmed' }));
          notify(t('pool_scheduling.unconfirmed'), 'warning');
        }
      }
    } finally {
      if (alive.current) setReview(null);
      end();
    }
  };

  const recover = async () => {
    if (!pending[id] || !begin()) return;
    try {
      await verify(id, pending[id]);
    } catch (failure) {
      if (alive.current) {
        const status = (failure as { status?: number }).status;
        const code = status === 404 ? 'operation_unknown' : schedulingError(failure);
        setErrors((old) => ({ ...old, [id]: code }));
        setErrorDetails((old) => ({ ...old, [id]: schedulingErrorDetail(failure) }));
        if (status === 409) {
          setPending((old) => ({ ...old, [id]: '' }));
          setNotices((old) => ({ ...old, [id]: '' }));
        }
      }
    } finally {
      end();
    }
  };

  // Overview / pool admin actions (unified directly into the workspace).
  const saveAdminDraft = async (targetDraft: PoolDraft): Promise<boolean> => {
    if (!inventory || adminWriteDisabled) return false;
    const access = inventory.config.access as { 'api-keys'?: unknown } | undefined;
    const invalid = validatePoolDraft(targetDraft, access?.['api-keys']);
    if (invalid) {
      const message = t(`account_pools.${invalid}`);
      setAdminError(invalid);
      notify(message, 'error');
      return false;
    }
    if (!begin()) return false;
    const modeChanged = inventory.draft.settings.enabled !== targetDraft.settings.enabled;
    try {
      await admin.saveConfig(inventory.etag, poolConfigPatch(targetDraft));
      if (!alive.current) return false;
      useConfigStore.getState().clearCache();
      setAdminReview(false);
      const next = await loadInventory(false);
      if (!next) return false;
      if (!samePoolDraft(next.draft, targetDraft)) {
        setAdminError('membership_not_confirmed');
        setAdminNeedsRefresh(true);
        notify(t('account_pools.membership_not_confirmed'), 'error');
        return false;
      }
      const message = t(modeChanged ? 'account_pools.restart_required' : 'account_pools.saved');
      notify(message, 'success');
      if (id) void load(id, false, true);
      return true;
    } catch (failure) {
      if (alive.current) {
        const classified = classifyAccountPoolError(failure);
        setAdminError(classified.code);
        if (classified.requiresRefresh) setAdminNeedsRefresh(true);
        setAdminReview(false);
        notify(
          t(`account_pools.${classified.code}`, { defaultValue: t('account_pools.failed') }),
          'error'
        );
      }
      return false;
    } finally {
      end();
    }
  };

  const assignMember = async () => {
    if (!assignment || !inventory || adminWriteDisabled || !begin()) return;
    const targetPoolId = assignment.poolId;
    try {
      if ('family' in assignment.member) {
        await admin.saveConfig(
          inventory.etag,
          configMembershipPatch(inventory.config, assignment.member, targetPoolId)
        );
      } else {
        await admin.assign(assignment.member, targetPoolId);
      }
      if (!alive.current) return;
      useConfigStore.getState().clearCache();
      setAssignment(null);
      setAddMemberOpen(false);
      const next = await loadInventory(true);
      if (!next) return;
      const state = verifyPoolMembership(next, assignment.member, targetPoolId);
      notify(
        t(state === 'pending' ? 'account_pools.config_saved' : 'account_pools.member_saved'),
        'success'
      );
      if (id) void load(id);
    } catch (failure) {
      if (alive.current) {
        const classified = classifyAccountPoolError(failure);
        setAdminError(classified.code);
        if (classified.requiresRefresh) setAdminNeedsRefresh(true);
        setAssignment(null);
        notify(
          t(`account_pools.${classified.code}`, { defaultValue: t('account_pools.failed') }),
          'error'
        );
      }
    } finally {
      end();
    }
  };

  const removePool = async () => {
    if (
      !inventory ||
      !deletingPool ||
      adminDirty ||
      poolRemovalBlockers(inventory, deletingPool).length ||
      adminWriteDisabled ||
      !begin()
    )
      return;
    const removedId = deletingPool;
    try {
      await admin.saveConfig(
        inventory.etag,
        poolConfigPatch(removePoolFromDraft(inventory.draft, removedId))
      );
      if (!alive.current) return;
      useConfigStore.getState().clearCache();
      setDeletingPool(null);
      const next = await loadInventory(false);
      if (!next) return;
      if (next.draft.settings.pools.some((pool) => pool.id === removedId)) {
        setAdminError('membership_not_confirmed');
        setAdminNeedsRefresh(true);
        notify(t('account_pools.membership_not_confirmed'), 'error');
        return;
      }
      if (memberFilter === removedId) setMemberFilter('*');
      notify(t('account_pools.deleted'), 'success');
      if (id === removedId) choose('');
    } catch (failure) {
      if (alive.current) {
        const classified = classifyAccountPoolError(failure);
        setAdminError(classified.code);
        if (classified.requiresRefresh) setAdminNeedsRefresh(true);
        setDeletingPool(null);
        notify(
          t(`account_pools.${classified.code}`, { defaultValue: t('account_pools.failed') }),
          'error'
        );
      }
    } finally {
      end();
    }
  };

  const choose = (poolID: string, nextTab: Tab = 'schedule') =>
    setParams(poolID ? { pool: poolID, tab: nextTab } : {});
  const chooseOverview = (section: OverviewSection) =>
    setParams(section === 'pools' ? {} : { section });
  const edit = (field: 'policy' | 'candidate', next: PoolPolicy) =>
    setDrafts((old) => ({ ...old, [id]: { ...old[id], [field]: next } }));

  const pools = inventory?.draft.settings.pools ?? [];
  const rows = useMemo(() => (inventory ? poolMemberRows(inventory) : []), [inventory]);
  const { counts, memberStats } = useMemo(() => {
    const nextCounts: Record<string, number> = {};
    const nextStats: Record<string, PoolCardRuntimeStat> = {};
    for (const row of rows) {
      const pid = 'family' in row ? row.poolId : row.pool_id;
      nextCounts[pid] = (nextCounts[pid] || 0) + 1;
    }
    for (const member of inventory?.members ?? []) {
      const pid = member.pool_id;
      if (!pid) continue;
      if (!nextStats[pid]) nextStats[pid] = { rpmUsed: 0, rpmCapacity: 0, inFlight: 0 };
      nextStats[pid].rpmUsed += member.rpm_used ?? 0;
      nextStats[pid].inFlight += member.in_flight ?? 0;
      if (!member.disabled && member.rpm_limit && member.rpm_limit > 0) {
        nextStats[pid].rpmCapacity += member.rpm_limit;
      }
    }
    return { counts: nextCounts, memberStats: nextStats };
  }, [inventory, rows]);

  const assignOptions = [
    { value: '', label: t('account_pools.unassigned') },
    ...pools.filter((pool) => pool.enabled).map((pool) => ({ value: pool.id, label: pool.name })),
  ];
  const deleteBlockers =
    inventory && deletingPool
      ? [...(adminDirty ? ['save_first'] : []), ...poolRemovalBlockers(inventory, deletingPool)]
      : [];

  const refreshAll = () => {
    if (id) {
      void load(id);
      void loadInventory(true);
    } else if (adminDirty) {
      confirm({
        title: t('account_pools.discard'),
        message: t('account_pools.discard_hint'),
        onConfirm: () => void loadInventory(false),
      });
    } else {
      void loadInventory(false);
    }
  };

  const candidatesToAddToPool = useMemo(() => {
    if (!id || !inventory) return [];
    const needle = addMemberSearch.trim().toLowerCase();
    return rows.filter((row) => {
      const currentPool = 'family' in row ? row.poolId : row.pool_id;
      if (currentPool === id) return false;
      const source = 'family' in row ? 'config' : row.source;
      if (source === 'plugin') return false;
      const provider = 'family' in row ? row.family : row.provider;
      const identity = 'family' in row ? row.authIndex : row.id;
      return `${row.name} ${provider} ${identity}`.toLowerCase().includes(needle);
    });
  }, [id, inventory, rows, addMemberSearch]);

  return (
    <main className={styles.page}>
      <header className={styles.heading}>
        <div>
          <div className={styles.breadcrumbRow}>
            {id && (
              <Button size="sm" variant="ghost" onClick={() => choose('')}>
                ← {t('pool_scheduling.overview')}
              </Button>
            )}
            <span className={styles.eyebrow}>CPA / {t('pool_scheduling.title')}</span>
          </div>
          <h1>{view?.name ?? t('pool_scheduling.title')}</h1>
          <p>{t('pool_scheduling.description')}</p>
        </div>
        <div className={styles.actions}>
          {id && (
            <div className={styles.poolSwitcher}>
              <Select
                ariaLabel={t('account_pools.select_pool')}
                value={id}
                disabled={busy}
                size="sm"
                fullWidth={false}
                onChange={(value) => choose(value)}
                options={[
                  { value: '', label: t('pool_scheduling.overview') },
                  ...pools.map((pool) => ({
                    value: pool.id,
                    label:
                      pool.name +
                      (drafts[pool.id] && draftIsDirty(drafts[pool.id])
                        ? ` · ${t('pool_scheduling.unsaved')}`
                        : ''),
                  })),
                ]}
              />
            </div>
          )}
          <ToggleSwitch
            label={t('pool_scheduling.auto_refresh')}
            checked={autoRefresh}
            disabled={!connected}
            onChange={setAutoRefresh}
          />
          <Button
            variant="secondary"
            size="sm"
            disabled={!connected || busy || loading}
            onClick={refreshAll}
          >
            <IconRefreshCw size={14} /> {t('account_pools.refresh')}
          </Button>
        </div>
      </header>

      {connected && (
        <PoolRuntimeBanner
          runtime={runtime}
          failed={runtimeFailed}
          savedEnabled={inventory?.draft.settings.enabled}
        />
      )}
      {!connected && (
        <p role="alert" className={styles.warning}>
          {t('account_pools.disconnected')}
        </p>
      )}
      {adminError && (
        <div role="alert" className={styles.errorBanner}>
          <div>
            <strong>
              {t(`account_pools.${adminError}`, { defaultValue: t('account_pools.failed') })}
            </strong>
            {adminNeedsRefresh && <small>{t('account_pools.reload_before_retry')}</small>}
          </div>
          <div className={styles.actions}>
            {adminNeedsRefresh && (
              <Button size="sm" variant="secondary" onClick={() => void loadInventory(false)}>
                {t('account_pools.refresh')}
              </Button>
            )}
            <Button size="sm" variant="ghost" onClick={() => setAdminError('')}>
              {t('pool_scheduling.dismiss')}
            </Button>
          </div>
        </div>
      )}
      {id && currentError && (
        <div role="alert" className={styles.errorBanner}>
          <div>
            <strong>
              {t(`pool_scheduling.error_${currentError}`, {
                defaultValue: t('pool_scheduling.error_failed'),
              })}
            </strong>
            {currentErrorDetail && <small>{currentErrorDetail}</small>}
          </div>
          <div className={styles.actions}>
            <Button size="sm" variant="secondary" disabled={busy} onClick={() => void load(id)}>
              {t('account_pools.refresh')}
            </Button>
            {!isBlockingSchedulingError(currentError) && (
              <Button
                size="sm"
                variant="ghost"
                onClick={() => {
                  setErrors((old) => ({ ...old, [id]: '' }));
                  setErrorDetails((old) => ({ ...old, [id]: '' }));
                }}
              >
                {t('pool_scheduling.dismiss')}
              </Button>
            )}
          </div>
        </div>
      )}
      {id && notices[id] && (
        <p role="status" className={styles.note}>
          {t(`pool_scheduling.${notices[id]}`)}
        </p>
      )}
      {id && pending[id] && (
        <div className={styles.pending}>
          <span>{t('pool_scheduling.unconfirmed')}</span>
          <div className={styles.actions}>
            <Button disabled={busy} variant="secondary" onClick={() => void recover()}>
              {t('pool_scheduling.check_operation')}
            </Button>
            {currentError === 'operation_unknown' && (
              <Button
                disabled={busy}
                variant="secondary"
                onClick={async () => {
                  if (!begin()) return;
                  try {
                    const next = await load(id);
                    if (next && !next.pending_operations.length && alive.current) {
                      setPending((old) => ({ ...old, [id]: '' }));
                      setNotices((old) => ({ ...old, [id]: '' }));
                    }
                  } finally {
                    end();
                  }
                }}
              >
                {t('pool_scheduling.clear_operation')}
              </Button>
            )}
          </div>
        </div>
      )}
      {loading && <p role="status">{t('account_pools.loading')}</p>}

      {!id && inventory && adminDraft && (
        <>
          <div className={styles.overviewSummary}>
            <span>
              <b>{pools.length}</b> {t('account_pools.pools')}
            </span>
            <span>
              <b>{rows.length}</b> {t('account_pools.accounts_unit')}
            </span>
            <button
              type="button"
              className={styles.linkStat}
              onClick={() => {
                setMemberFilter('');
                chooseOverview('members');
              }}
            >
              <b>{counts[''] || 0}</b> {t('account_pools.unassigned')}
            </button>
          </div>
          <nav className={styles.tabs} role="tablist" aria-label={t('pool_scheduling.overview')}>
            {overviewSections.map((section, index) => (
              <button
                key={section}
                ref={(node) => {
                  overviewTabRefs.current[index] = node;
                }}
                role="tab"
                type="button"
                id={`overview-tab-${section}`}
                aria-controls={`overview-panel-${section}`}
                aria-selected={overviewSection === section}
                tabIndex={overviewSection === section ? 0 : -1}
                onClick={() => chooseOverview(section)}
                onKeyDown={(event) => {
                  let next: number;
                  if (event.key === 'ArrowRight') next = (index + 1) % overviewSections.length;
                  else if (event.key === 'ArrowLeft')
                    next = (index - 1 + overviewSections.length) % overviewSections.length;
                  else if (event.key === 'Home') next = 0;
                  else if (event.key === 'End') next = overviewSections.length - 1;
                  else return;
                  event.preventDefault();
                  chooseOverview(overviewSections[next]);
                  overviewTabRefs.current[next]?.focus();
                }}
              >
                {t(`account_pools.tab_${section}`)}
              </button>
            ))}
          </nav>
          <section
            className={styles.stack}
            role="tabpanel"
            id={`overview-panel-${overviewSection}`}
            aria-labelledby={`overview-tab-${overviewSection}`}
          >
            {overviewSection === 'pools' && (
              <PoolControls
                draft={adminDraft}
                savedIds={pools.map((pool) => pool.id)}
                disabled={adminWriteDisabled}
                apiBase={apiBase}
                counts={counts}
                memberStats={memberStats}
                directSaveAvailable={!adminDirty}
                onChange={setAdminDraft}
                onSaveDraft={saveAdminDraft}
                onOpenPool={(poolId) => choose(poolId)}
                onDelete={setDeletingPool}
                onMembers={(poolId) => {
                  setMemberFilter(poolId);
                  chooseOverview('members');
                }}
              />
            )}
            {overviewSection === 'members' && (
              <PoolMembers
                snapshot={inventory}
                filter={memberFilter}
                onFilter={setMemberFilter}
                disabled={adminWriteDisabled}
                dirty={adminDirty}
                onAssign={(member, poolId) => setAssignment({ member, poolId })}
              />
            )}
            {overviewSection === 'access' && (
              <ClientControls
                draft={adminDraft}
                disabled={adminWriteDisabled}
                onChange={setAdminDraft}
              />
            )}
            {overviewSection === 'settings' && (
              <PoolSettings
                draft={adminDraft}
                disabled={adminWriteDisabled}
                onChange={setAdminDraft}
              />
            )}
          </section>
          {adminDirty && (
            <div className={styles.saveBar}>
              <div>
                <strong>{t('account_pools.unsaved')}</strong>
                <span>{t('account_pools.review_hint')}</span>
              </div>
              <div className={styles.actions}>
                <Button
                  variant="secondary"
                  disabled={busy}
                  onClick={() => {
                    setAdminDraft(structuredClone(inventory.draft));
                    setAdminError('');
                  }}
                >
                  {t('account_pools.discard')}
                </Button>
                <Button
                  disabled={adminWriteDisabled}
                  onClick={() => {
                    const access = inventory.config.access as { 'api-keys'?: unknown } | undefined;
                    const invalid = validatePoolDraft(adminDraft, access?.['api-keys']);
                    if (invalid) {
                      setAdminError(invalid);
                      notify(t(`account_pools.${invalid}`), 'error');
                      return;
                    }
                    setAdminReview(true);
                  }}
                >
                  {t('account_pools.review_save')}
                </Button>
              </div>
            </div>
          )}
          <details className={styles.advanced}>
            <summary>{t('pool_scheduling.legacy_tools')}</summary>
            <p>{t('pool_scheduling.legacy_scope')}</p>
            <div className={styles.actions}>
              <Link to="/routing/legacy">{t('nav.routing')}</Link>
              <Link to="/quota-shadow/legacy">{t('quota_shadow.title')}</Link>
            </div>
          </details>
        </>
      )}

      {id && view && draft && (
        <>
          <div className={styles.statusLine}>
            <code>/pools/{id}</code>
            <span className={`${styles.badge} ${view.enabled ? styles.badgeEnabled : ''}`}>
              {t(view.enabled ? 'account_pools.enabled_badge' : 'account_pools.disabled_badge')}
            </span>
            <span className={styles.badge}>
              {t('pool_scheduling.revision', {
                saved: view.scheduling?.revision ?? 0,
                active: view.effective_revision,
              })}
            </span>
            {view.legacy && <span className={styles.badgeWarn}>{t('pool_scheduling.legacy')}</span>}
            {view.isolation_enabled === false && (
              <span className={styles.badgeWarn}>{t('pool_scheduling.isolation_inactive')}</span>
            )}
          </div>
          {(view.drift || instanceChanged) && (
            <p role="alert" className={styles.warning}>
              {t('pool_scheduling.drift')}
            </p>
          )}
          {!view.storage_writable && (
            <p role="alert" className={styles.warning}>
              {t('pool_scheduling.error_storage_capability_unsupported')}
            </p>
          )}
          {conflict && (
            <div className={styles.warning}>
              <p>{t('pool_scheduling.conflict_hint')}</p>
              <Button
                variant="secondary"
                disabled={busy || instanceChanged}
                onClick={() => {
                  setDrafts((old) => ({ ...old, [id]: { ...old[id], base: snapshot } }));
                  setErrors((old) => ({ ...old, [id]: '' }));
                  setErrorDetails((old) => ({ ...old, [id]: '' }));
                }}
              >
                {t('pool_scheduling.rebase')}
              </Button>
            </div>
          )}
          <Metrics
            metrics={view.metrics}
            rpmEnabled={(view.suggested_policy['rate-limit']?.['per-account-rpm'] ?? 0) > 0}
          />
          <nav className={styles.tabs} role="tablist" aria-label={t('pool_scheduling.title')}>
            {tabs.map((name, index) => (
              <button
                key={name}
                ref={(node) => {
                  tabRefs.current[index] = node;
                }}
                role="tab"
                type="button"
                id={`schedule-tab-${name}`}
                aria-controls={`schedule-panel-${name}`}
                aria-selected={tab === name}
                tabIndex={tab === name ? 0 : -1}
                onClick={() => choose(id, name)}
                onKeyDown={(event) => {
                  let next: number;
                  if (event.key === 'ArrowRight') next = (index + 1) % tabs.length;
                  else if (event.key === 'ArrowLeft')
                    next = (index + tabs.length - 1) % tabs.length;
                  else if (event.key === 'Home') next = 0;
                  else if (event.key === 'End') next = tabs.length - 1;
                  else return;
                  event.preventDefault();
                  choose(id, tabs[next]);
                  tabRefs.current[next]?.focus();
                }}
              >
                {t(`pool_scheduling.tab_${name}`)}
                {name === 'accounts' && ` (${view.members.length})`}
                {name === 'records' && view.recent.length > 0 && ` (${view.recent.length})`}
              </button>
            ))}
          </nav>
          <section
            className={styles.stack}
            role="tabpanel"
            id={`schedule-panel-${tab}`}
            aria-labelledby={`schedule-tab-${tab}`}
            key={`${id}:${tab}`}
          >
            {tab === 'schedule' && (
              <>
                {view.legacy && (
                  <div className={styles.callout}>
                    <div>
                      <strong>{t('pool_scheduling.migrate')}</strong>
                      <p>{t('pool_scheduling.migration_hint')}</p>
                    </div>
                    <Button
                      disabled={disabled || conflict || policyErrorCount > 0}
                      onClick={() =>
                        void stage({
                          kind: 'policy',
                          label: 'migrate',
                          body: { policy: draft.policy },
                          before: draft.base.workspace.suggested_policy,
                          after: draft.policy,
                        })
                      }
                    >
                      {t('pool_scheduling.migrate')}
                    </Button>
                  </div>
                )}
                <div className={styles.surface}>
                  <div className={styles.sectionHeading}>
                    <div>
                      <h2>{t('pool_scheduling.policy')}</h2>
                      <p>{t('pool_scheduling.policy_hint')}</p>
                    </div>
                    <div className={styles.actions}>
                      {effectiveRulePreset(view.suggested_policy) !== 'default' && (
                        <span className={styles.badge}>
                          {t(`pool_scheduling.value_${effectiveRulePreset(view.suggested_policy)}`)}
                        </span>
                      )}
                      <span className={styles.badge}>
                        {t(`pool_scheduling.value_${view.suggested_policy.selection.algorithm}`)}
                      </span>
                    </div>
                  </div>
                  <PolicyEditor
                    policy={draft.policy}
                    members={view.members}
                    disabled={disabled}
                    fieldErrors={policyFieldErrors}
                    onSwitchToExperiment={() => {
                      const nextCandidate = structuredClone(draft.policy);
                      setDrafts((old) => ({
                        ...old,
                        [id]: {
                          ...old[id],
                          candidate: nextCandidate,
                          policy: normalizePolicy(old[id].base.workspace.suggested_policy),
                        },
                      }));
                      choose(id, 'experiments');
                    }}
                    onChange={(next) => edit('policy', next)}
                  />
                </div>
                <ExplainPanel
                  key={id}
                  pool={view}
                  policy={draft.policy}
                  draftDirty={policyIsDirty(draft)}
                  connection={connection}
                />
              </>
            )}
            {tab === 'accounts' && (
              <PoolAccountsTab
                view={view}
                inventory={inventory}
                disabled={adminWriteDisabled || adminDirty}
                onAddClick={() => {
                  setAddMemberSearch('');
                  setAddMemberOpen(true);
                }}
                onMoveMember={(member, currentPoolId) =>
                  setAssignment({ member, poolId: currentPoolId })
                }
              />
            )}
            {tab === 'records' && <DecisionsPanel view={view} />}
            {tab === 'experiments' && (
              <>
                <div className={styles.surface}>
                  <div className={styles.sectionHeading}>
                    <div>
                      <h2>{t('pool_scheduling.tab_experiments')}</h2>
                      <p>{t('pool_scheduling.shadow_hint')}</p>
                    </div>
                    <span className={styles.badge}>
                      {t(`pool_scheduling.mode_${view.scheduling?.experiment.mode ?? 'off'}`)}
                      {view.scheduling?.experiment.mode === 'canary' &&
                        ` · ${view.scheduling.experiment.percentage}%`}
                    </span>
                  </div>
                  <Metrics metrics={view.experiment_metrics[0]} shadow />
                  <p className={styles.note}>{t('pool_scheduling.canary_hint')}</p>
                  {view.scheduling?.experiment.mode === 'canary' && (
                    <div className={styles.formGrid}>
                      <div>
                        <h3>{t('pool_scheduling.baseline')}</h3>
                        <Metrics metrics={view.experiment_metrics[1]} attemptsOnly />
                      </div>
                      <div>
                        <h3>{t('pool_scheduling.candidate')}</h3>
                        <Metrics metrics={view.experiment_metrics[2]} attemptsOnly />
                      </div>
                    </div>
                  )}
                  <PolicyEditor
                    policy={draft.candidate}
                    members={view.members}
                    disabled={disabled || view.scheduling?.experiment.mode === 'canary'}
                    fieldErrors={candidateFieldErrors}
                    onChange={(next) => edit('candidate', next)}
                  />
                  {candidateIsDirty(draft) && (
                    <div className={styles.pending}>
                      <span>
                        {t('pool_scheduling.candidate')} · {t('pool_scheduling.unsaved')}
                      </span>
                      <Button
                        variant="secondary"
                        disabled={busy || Boolean(pending[id])}
                        onClick={() => edit('candidate', makePolicyDraft(snapshot).candidate)}
                      >
                        {t('account_pools.discard')}
                      </Button>
                    </div>
                  )}
                  <div className={styles.actions}>
                    <Button
                      disabled={
                        disabled ||
                        view.legacy ||
                        view.scheduling?.experiment.mode === 'canary' ||
                        candidateErrorCount > 0
                      }
                      onClick={() =>
                        void stage({
                          kind: 'experiment',
                          label: 'start_shadow',
                          before: view.suggested_policy,
                          after: draft.candidate,
                          body: {
                            experiment: {
                              mode: 'shadow',
                              'candidate-policy': draft.candidate,
                              'min-samples': 20,
                              'min-observation': '1m',
                            },
                          },
                        })
                      }
                    >
                      {t('pool_scheduling.start_shadow')}
                    </Button>
                    {view.scheduling?.experiment.mode !== 'off' && view.scheduling && (
                      <>
                        {[1, 5, 25, 100].map((percentage) => (
                          <Button
                            key={percentage}
                            variant="secondary"
                            disabled={
                              disabled ||
                              !samePolicy(
                                draft.candidate,
                                view.scheduling!.experiment['candidate-policy']!
                              )
                            }
                            onClick={() =>
                              void stage({
                                kind: 'experiment',
                                label: 'start_canary',
                                trafficPercent: percentage,
                                before: view.suggested_policy,
                                after: draft.candidate,
                                body: {
                                  experiment: {
                                    ...view.scheduling!.experiment,
                                    mode: 'canary',
                                    percentage,
                                  },
                                },
                              })
                            }
                          >
                            {t('pool_scheduling.canary_percent', { percent: percentage })}
                          </Button>
                        ))}
                        <Button
                          variant="secondary"
                          disabled={disabled}
                          onClick={() =>
                            void stage({
                              kind: 'experiment',
                              label: 'stop_experiment',
                              body: { experiment: { mode: 'off' } },
                            })
                          }
                        >
                          {t('pool_scheduling.stop_experiment')}
                        </Button>
                      </>
                    )}
                    {view.scheduling?.experiment.mode === 'canary' && (
                      <Button
                        disabled={disabled}
                        onClick={() =>
                          void stage({
                            kind: 'promotions',
                            label: 'promote',
                            body: {},
                            before: view.suggested_policy,
                            after: view.scheduling!.experiment['candidate-policy'],
                          })
                        }
                      >
                        {t('pool_scheduling.promote')}
                      </Button>
                    )}
                  </div>
                </div>
                <History
                  pool={view}
                  connection={connection}
                  disabled={disabled}
                  onRollback={(revision) =>
                    void stage({
                      kind: 'rollbacks',
                      label: 'rollback',
                      body: { revision },
                      targetRevision: revision,
                    })
                  }
                />
              </>
            )}
            {tab === 'access' && (
              <Access
                view={view}
                apiBase={apiBase}
                onOpenGrants={() => chooseOverview('access')}
                onDeletePool={() => setDeletingPool(view.id)}
              />
            )}
          </section>
          {tab === 'schedule' && (policyIsDirty(draft) || view.legacy) && (
            <div className={styles.saveBar}>
              <div>
                <strong>{view.name}</strong>
                <span>
                  {policyErrorCount > 0
                    ? t('pool_scheduling.validation_summary', { count: policyErrorCount })
                    : t(view.legacy ? 'pool_scheduling.migration_hint' : 'pool_scheduling.unsaved')}
                </span>
              </div>
              <div className={styles.actions}>
                <Button
                  variant="secondary"
                  disabled={busy || Boolean(pending[id])}
                  onClick={() => {
                    setDrafts((old) => ({
                      ...old,
                      [id]: {
                        ...makePolicyDraft(snapshot),
                        candidate: old[id].candidate,
                      },
                    }));
                    setErrors((old) => ({ ...old, [id]: '' }));
                    setErrorDetails((old) => ({ ...old, [id]: '' }));
                  }}
                >
                  {t('account_pools.discard')}
                </Button>
                <Button
                  disabled={disabled || conflict}
                  onClick={() =>
                    void stage({
                      kind: 'policy',
                      label: view.legacy ? 'migrate' : 'publish',
                      body: { policy: draft.policy },
                      before: draft.base.workspace.suggested_policy,
                      after: draft.policy,
                    })
                  }
                >
                  {t('pool_scheduling.review')}
                </Button>
              </div>
            </div>
          )}
        </>
      )}

      <Modal
        open={Boolean(review)}
        title={t('pool_scheduling.review')}
        onClose={() => setReview(null)}
        closeDisabled={busy}
        footer={
          <>
            <Button variant="secondary" disabled={busy} onClick={() => setReview(null)}>
              {t('account_pools.cancel')}
            </Button>
            <Button loading={busy} onClick={() => void publish()}>
              {t(`pool_scheduling.${review?.label ?? 'publish'}`)}
            </Button>
          </>
        }
      >
        {review && (
          <div className={styles.stack}>
            <p>{t('pool_scheduling.review_scope', { pool: review.pool })}</p>
            <p>{t(`pool_scheduling.${review.label}_hint`)}</p>
            {review.targetRevision !== undefined && <strong>v{review.targetRevision}</strong>}
            {review.trafficPercent !== undefined && (
              <strong>
                {t('pool_scheduling.canary_percent', { percent: review.trafficPercent })}
              </strong>
            )}
            {review.before && review.after && (
              <PolicyDiff
                before={review.before}
                after={review.after}
                showAll={review.label === 'migrate'}
                workspace={snapshots[review.pool]?.workspace}
              />
            )}
            {review.kind === 'experiment' && (
              <p className={styles.note}>{t('pool_scheduling.evidence_hint')}</p>
            )}
          </div>
        )}
      </Modal>

      <Modal
        open={adminReview}
        title={t('account_pools.review_save')}
        onClose={() => setAdminReview(false)}
        closeDisabled={busy}
        footer={
          <>
            <Button variant="secondary" disabled={busy} onClick={() => setAdminReview(false)}>
              {t('account_pools.cancel')}
            </Button>
            <Button
              loading={busy}
              disabled={adminWriteDisabled || !adminDraft}
              onClick={() => adminDraft && void saveAdminDraft(adminDraft)}
            >
              {t('account_pools.save')}
            </Button>
          </>
        }
      >
        <p>{t('account_pools.review_hint')}</p>
        <p>
          {t('account_pools.review_counts', {
            pools: adminDraft?.settings.pools.length ?? 0,
            clients: (adminDraft?.clients.length || 0) + (adminDraft?.providerClients.length || 0),
          })}
        </p>
        {inventory?.draft.settings.enabled !== adminDraft?.settings.enabled && (
          <p className={styles.note}>{t('account_pools.restart_hint')}</p>
        )}
      </Modal>

      <Modal
        open={Boolean(assignment)}
        title={t('account_pools.assign')}
        onClose={() => setAssignment(null)}
        closeDisabled={busy}
        footer={
          <>
            <Button variant="secondary" disabled={busy} onClick={() => setAssignment(null)}>
              {t('account_pools.cancel')}
            </Button>
            <Button
              loading={busy}
              disabled={
                adminWriteDisabled ||
                !assignment ||
                !assignOptions.some((item) => item.value === assignment.poolId)
              }
              onClick={() => void assignMember()}
            >
              {t('account_pools.save')}
            </Button>
          </>
        }
      >
        {assignment && (
          <div className={styles.stack}>
            <strong>{assignment.member.name}</strong>
            {!('family' in assignment.member) && <code>{assignment.member.id}</code>}
            <Select
              ariaLabel={t('account_pools.select_pool')}
              value={assignment.poolId}
              options={assignOptions}
              disabled={busy}
              onChange={(poolId) => setAssignment({ ...assignment, poolId })}
            />
            <p className={styles.caption}>
              {t(
                'family' in assignment.member
                  ? 'account_pools.config_move_hint'
                  : 'account_pools.move_hint'
              )}
            </p>
          </div>
        )}
      </Modal>

      <Modal
        open={addMemberOpen && Boolean(id)}
        title={t('pool_scheduling.add_account_to_pool', { pool: view?.name ?? id })}
        onClose={() => setAddMemberOpen(false)}
        closeDisabled={busy}
        footer={
          <Button variant="secondary" disabled={busy} onClick={() => setAddMemberOpen(false)}>
            {t('account_pools.cancel')}
          </Button>
        }
      >
        <div className={styles.stack}>
          <Input
            label={t('account_pools.search')}
            value={addMemberSearch}
            onChange={(event) => setAddMemberSearch(event.target.value)}
          />
          <div className={styles.accountList}>
            {candidatesToAddToPool.slice(0, 30).map((row) => {
              const configMember = 'family' in row;
              const currentPool = configMember ? row.poolId : row.pool_id;
              const key = configMember ? `${row.family}:${row.group}:${row.key}` : row.id;
              return (
                <div key={key} className={styles.addMemberRow}>
                  <div className={styles.identity}>
                    <strong>{row.name}</strong>
                    <small>
                      {configMember ? row.family : row.provider} ·{' '}
                      {currentPool
                        ? `${t('account_pools.current_pool')}: ${currentPool}`
                        : t('account_pools.unassigned')}
                    </small>
                  </div>
                  <Button
                    size="sm"
                    variant="secondary"
                    disabled={busy || !view?.enabled}
                    onClick={() => {
                      setAddMemberOpen(false);
                      setAssignment({ member: row, poolId: id });
                    }}
                  >
                    {t('pool_scheduling.move_here')}
                  </Button>
                </div>
              );
            })}
            {!candidatesToAddToPool.length && (
              <p className={styles.empty}>{t('account_pools.empty_members')}</p>
            )}
          </div>
        </div>
      </Modal>

      <Modal
        open={Boolean(deletingPool)}
        title={t('account_pools.delete_pool')}
        onClose={() => setDeletingPool(null)}
        closeDisabled={busy}
        footer={
          <>
            <Button variant="secondary" disabled={busy} onClick={() => setDeletingPool(null)}>
              {t('account_pools.cancel')}
            </Button>
            <Button
              variant="danger"
              loading={busy}
              disabled={adminWriteDisabled || deleteBlockers.length > 0}
              onClick={() => void removePool()}
            >
              {t('account_pools.delete_pool')}
            </Button>
          </>
        }
      >
        <div className={styles.stack}>
          <strong>
            {pools.find((pool) => pool.id === deletingPool)?.name} <code>{deletingPool}</code>
          </strong>
          <p>{t('account_pools.delete_hint')}</p>
          {deleteBlockers.length ? (
            <div role="alert" className={styles.warning}>
              {deleteBlockers.map((reason) => (
                <p key={reason}>{t(`account_pools.${reason}`)}</p>
              ))}
            </div>
          ) : (
            <p className={styles.note}>{t('account_pools.delete_grants_hint')}</p>
          )}
        </div>
      </Modal>
    </main>
  );
}

function PoolAccountsTab({
  view,
  inventory,
  disabled,
  onAddClick,
  onMoveMember,
}: {
  view: PoolWorkspace;
  inventory?: PoolSnapshot;
  disabled: boolean;
  onAddClick: () => void;
  onMoveMember: (member: PoolMember | ConfigPoolMember, currentPoolId: string) => void;
}) {
  const { t } = useTranslation();
  const [search, setSearch] = useState('');
  const [healthFilter, setHealthFilter] = useState('*');
  const [limit, setLimit] = useState(40);

  const findAdminMember = (memberId: string): PoolMember | ConfigPoolMember | undefined => {
    if (!inventory) return undefined;
    const direct = inventory.members.find((item) => item.id === memberId && item.source !== 'config');
    if (direct) return direct;
    const runtimeMatch = inventory.members.find((item) => item.id === memberId);
    if (runtimeMatch) {
      return inventory.configMembers.find((item) => item.authIndex === runtimeMatch.auth_index);
    }
    return undefined;
  };

  const members = view.members.filter((member) => {
    const matchesSearch = `${member.name} ${member.provider} ${member.id}`
      .toLowerCase()
      .includes(search.toLowerCase());
    if (!matchesSearch) return false;
    const saturated = (member.rpm_limit ?? 0) > 0 && (member.rpm_used ?? 0) >= (member.rpm_limit ?? 0);
    if (healthFilter === 'saturated') return saturated;
    if (healthFilter === 'unavailable') {
      return member.disabled || member.unavailable || (member.cooldown_seconds ?? 0) > 0;
    }
    if (healthFilter === 'ready') {
      return !member.disabled && !member.unavailable && !saturated;
    }
    return true;
  });

  return (
    <div className={styles.surface}>
      <div className={styles.sectionHeading}>
        <div>
          <h2>{t('pool_scheduling.tab_accounts')}</h2>
          <p>{t('pool_scheduling.members_hint')}</p>
        </div>
        <Button size="sm" disabled={disabled || !view.enabled} onClick={onAddClick}>
          <IconPlus size={14} /> {t('pool_scheduling.add_account')}
        </Button>
      </div>
      <div className={styles.filterRow}>
        <Input
          label={t('account_pools.search')}
          value={search}
          onChange={(event) => {
            setSearch(event.target.value);
            setLimit(40);
          }}
        />
        <label className={styles.field}>
          <span>{t('pool_scheduling.status_col')}</span>
          <Select
            ariaLabel={t('pool_scheduling.status_col')}
            value={healthFilter}
            onChange={(value) => {
              setHealthFilter(value);
              setLimit(40);
            }}
            options={[
              { value: '*', label: t('account_pools.all_members') },
              { value: 'ready', label: t('pool_scheduling.filter_ready') },
              { value: 'saturated', label: t('pool_scheduling.filter_saturated') },
              { value: 'unavailable', label: t('pool_scheduling.filter_unavailable') },
            ]}
          />
        </label>
      </div>
      <div className={styles.accountList}>
        {members.slice(0, limit).map((member) => {
          const adminMember = findAdminMember(member.id);
          return (
            <div key={member.ref} className={styles.memberDetailRow}>
              <div className={styles.identity}>
                <strong>{member.name}</strong>
                <small>
                  {member.provider} · {t(`account_pools.source_${member.source}`, { defaultValue: member.source })}{' '}
                  · {member.tier_id ? `${member.tier_id} (${t('pool_scheduling.priority')} ${member.priority ?? 0})` : t('pool_scheduling.unlisted')}
                </small>
                <small>{member.id}</small>
              </div>
              <div>
                <RpmBadge
                  used={member.rpm_used ?? 0}
                  limit={member.rpm_limit ?? 0}
                  resetSeconds={member.rpm_reset_seconds ?? 0}
                  inFlight={member.in_flight}
                  disabled={member.disabled}
                  unavailable={member.unavailable}
                  cooldownSeconds={member.cooldown_seconds}
                />
              </div>
              <div className={styles.quotaCell}>
                <span>{t(`pool_scheduling.quota_${member.quota_state}`)}</span>
                <small>
                  {member.quota_observed_at && !member.quota_observed_at.startsWith('0001')
                    ? new Date(member.quota_observed_at).toLocaleString()
                    : '—'}
                </small>
              </div>
              <div>
                <Button
                  size="sm"
                  variant="secondary"
                  disabled={disabled || !adminMember || member.source === 'plugin'}
                  title={member.source === 'plugin' ? t('account_pools.source_managed') : undefined}
                  onClick={() => adminMember && onMoveMember(adminMember, view.id)}
                >
                  {t('account_pools.assign')}
                </Button>
              </div>
            </div>
          );
        })}
      </div>
      {!members.length && <p className={styles.empty}>{t('pool_scheduling.empty_members')}</p>}
      {members.length > limit && (
        <Button variant="secondary" onClick={() => setLimit(limit + 40)}>
          {t('pool_scheduling.more')}
        </Button>
      )}
    </div>
  );
}

export function Metrics({
  metrics,
  shadow = false,
  attemptsOnly = false,
  rpmEnabled = false,
}: {
  metrics?: PoolMetrics;
  shadow?: boolean;
  attemptsOnly?: boolean;
  rpmEnabled?: boolean;
}) {
  const { t } = useTranslation();
  const rpmUsedTotal = metrics?.rpm_used_total ?? 0;
  const rpmCapacityTotal = metrics?.rpm_capacity_total ?? 0;
  const rpmDisplay =
    rpmCapacityTotal > 0 ? `${rpmUsedTotal} / ${rpmCapacityTotal}` : `${rpmUsedTotal}`;
  const values: [string, string | number][] = shadow
    ? [
        ['samples', metrics?.selections ?? 0],
        ['comparable', metrics?.comparable ?? 0],
        ['differences', metrics?.differences ?? 0],
      ]
    : [
        ...(!attemptsOnly ? ([['pool_rpm', rpmDisplay]] as [string, string | number][]) : []),
        ['attempts', metrics?.attempts ?? 0],
        ['failed_attempts', metrics?.failed_attempts ?? 0],
        ...(attemptsOnly
          ? []
          : ([
              ['in_flight', metrics?.in_flight ?? 0],
              ['queued', metrics?.queued ?? 0],
              ...(rpmEnabled || (metrics?.rpm_queued ?? 0) > 0 || (metrics?.rpm_rejected ?? 0) > 0
                ? ([
                    ['rpm_queued', metrics?.rpm_queued ?? 0],
                    ['rpm_rejected', metrics?.rpm_rejected ?? 0],
                  ] as [string, string | number][])
                : []),
            ] as [string, string | number][])),
      ];
  return (
    <div>
      <div className={styles.metrics}>
        {values.map(([label, value]) => (
          <div key={label}>
            <span>{t(`pool_scheduling.${label}`)}</span>
            <strong>{value}</strong>
          </div>
        ))}
      </div>
      <p className={styles.caption}>{t('pool_scheduling.metrics_scope')}</p>
    </div>
  );
}

function History({
  pool,
  connection,
  disabled,
  onRollback,
}: {
  pool: PoolWorkspace;
  connection: ReturnType<typeof poolSchedulingConnection>;
  disabled: boolean;
  onRollback: (revision: number) => void;
}) {
  const { t } = useTranslation();
  const [items, setItems] = useState<PoolRevision[]>([]);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let alive = true;
    void connection
      .revisions(pool.id)
      .then((next) => {
        if (alive) setItems(next);
      })
      .catch(() => {
        if (alive) setFailed(true);
      });
    return () => {
      alive = false;
    };
  }, [connection, pool.id, pool.scheduling?.revision]);
  return (
    <details className={styles.advanced}>
      <summary>{t('pool_scheduling.history')}</summary>
      {failed && <p role="alert">{t('pool_scheduling.error_failed')}</p>}
      {items
        .filter((item) => item.instance_id === pool.scheduling?.['instance-id'])
        .map((item) => (
          <div className={styles.historyRow} key={item.operation_id}>
            <span>
              v{item.revision} · {item.kind} · {item.state}
              <small>{new Date(item.created_at).toLocaleString()}</small>
            </span>
            <Button
              variant="secondary"
              disabled={
                disabled ||
                item.state !== 'committed' ||
                item.policy_revision === pool.scheduling?.['policy-revision']
              }
              onClick={() => onRollback(item.policy_revision)}
            >
              {t('pool_scheduling.rollback')}
            </Button>
          </div>
        ))}
    </details>
  );
}

function Access({
  view,
  apiBase,
  onOpenGrants,
  onDeletePool,
}: {
  view: PoolWorkspace;
  apiBase: string;
  onOpenGrants: () => void;
  onDeletePool: () => void;
}) {
  const { t } = useTranslation();
  const notify = useNotificationStore((state) => state.showNotification);
  const copy = async (url: string) =>
    notify(t((await copyToClipboard(url)) ? 'account_pools.copied' : 'account_pools.copy_failed'));
  return (
    <div className={styles.surface}>
      <h2>{t('pool_scheduling.tab_access')}</h2>
      {['openai', 'anthropic', 'gemini'].map((protocol) => {
        const url = poolBaseURL(apiBase, view.id, protocol);
        return (
          <div className={styles.endpoint} key={protocol}>
            <strong>{protocol === 'openai' ? 'OpenAI' : protocol === 'anthropic' ? 'Anthropic' : 'Gemini'}</strong>
            <div className={styles.endpointCopyRow}>
              <code>{url}</code>
              <Button
                size="sm"
                variant="ghost"
                aria-label={`${t('account_pools.copy')} ${protocol}`}
                onClick={() => void copy(url)}
              >
                <IconCopy size={15} />
              </Button>
            </div>
          </div>
        );
      })}
      <p className={styles.note}>{t('pool_scheduling.capabilities')}</p>
      <div className={styles.actions}>
        <Button variant="secondary" onClick={onOpenGrants}>
          {t('account_pools.access')}
        </Button>
        <Button variant="ghost" onClick={onDeletePool}>
          {t('account_pools.delete_pool')}
        </Button>
      </div>
      <p className={styles.caption}>{t('pool_scheduling.delete_hint')}</p>
    </div>
  );
}

function PolicyDiff({
  before,
  after,
  workspace,
  showAll = false,
}: {
  before: PoolPolicy;
  after: PoolPolicy;
  workspace?: PoolWorkspace;
  showAll?: boolean;
}) {
  const { t } = useTranslation();
  const labels: Record<string, string> = {
    'rule-preset': 'rule_preset',
    'selection.algorithm': 'algorithm',
    'selection.fallback-algorithm': 'fallback',
    'selection.soft-limit-percent': 'soft_limit',
    'selection.max-quota-age': 'quota_age',
    'affinity.enabled': 'affinity',
    'affinity.ttl': 'affinity_ttl',
    'affinity.subagents': 'subagents',
    'affinity.rebind-on': 'rebind',
    'retry.extra-rounds': 'extra_rounds',
    'retry.max-credentials-per-round': 'max_credentials',
    'retry.max-attempts-total': 'max_attempts',
    'retry.max-acquire-wait': 'acquire_wait',
    'admission.max-in-flight': 'max_in_flight',
    'admission.max-queued': 'max_queued',
    'rate-limit.per-account-rpm': 'per_account_rpm',
    'rate-limit.burst': 'rpm_burst',
    'rate-limit.max-queued': 'rpm_max_queued',
    'rate-limit.max-wait': 'rpm_max_wait',
    'rate-limit.affinity-wait': 'rpm_affinity_wait',
  };
  const flatten = (policy: PoolPolicy): Record<string, string | number | boolean> => {
    const clean = normalizePolicy(policy);
    const entries: Record<string, string | number | boolean> = {};
    entries['rule-preset'] = effectiveRulePreset(clean);
    for (const group of ['selection', 'affinity', 'retry', 'admission'] as const) {
      for (const [key, value] of Object.entries(clean[group])) entries[`${group}.${key}`] = value;
    }
    if (clean['rate-limit']) {
      for (const [key, value] of Object.entries(clean['rate-limit'])) {
        if (value !== undefined) entries[`rate-limit.${key}`] = value;
      }
    }
    entries.unlisted = clean['unlisted-members'];
    for (const tier of clean.tiers) {
      entries[`tier:${tier.id}`] = tier.priority;
      for (const member of tier.members)
        entries[`member:${member['credential-ref']}`] =
          `${tier.id} · ${t('pool_scheduling.priority')} ${tier.priority} · ${t('pool_scheduling.weight')} ${member.weight}`;
    }
    return entries;
  };
  const old = flatten(before),
    next = flatten(after);
  const keys = [...new Set([...Object.keys(old), ...Object.keys(next)])].filter(
    (key) => showAll || old[key] !== next[key]
  );
  const display = (value: string | number | boolean | undefined) =>
    value === undefined
      ? '—'
      : typeof value === 'boolean'
        ? value
          ? '✓'
          : '—'
        : t(`pool_scheduling.value_${value}`, { defaultValue: String(value) });
  return (
    <div className={styles.tableScroll}>
      <table>
        <thead>
          <tr>
            <th>{t('pool_scheduling.change')}</th>
            <th>{t('pool_scheduling.before')}</th>
            <th>{t('pool_scheduling.after')}</th>
          </tr>
        </thead>
        <tbody>
          {keys.map((key) => (
            <tr key={key}>
              <th>
                {key.startsWith('member:')
                  ? (workspace?.members.find((member) => member.ref === key.slice(7))?.name ??
                    key.slice(7))
                  : key.startsWith('tier:')
                    ? key.slice(5)
                    : t(`pool_scheduling.${labels[key] ?? key}`)}
              </th>
              <td>{display(old[key])}</td>
              <td>{display(next[key])}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

export function LegacyScope({ children }: { children: ReactNode }) {
  const { t } = useTranslation();
  return (
    <div className={styles.stack}>
      <p className={styles.note}>
        {t('pool_scheduling.legacy_scope')}{' '}
        <Link to="/account-pools">{t('pool_scheduling.title')}</Link>
      </p>
      {children}
    </div>
  );
}

export function LegacyPoolGate({ children }: { children: ReactNode }) {
  const [enabled, setEnabled] = useState<boolean>();
  const [failed, setFailed] = useState(false);
  const [params] = useSearchParams();
  const { t } = useTranslation();
  useEffect(() => {
    let alive = true;
    const connection = accountPoolsConnection();
    void connection
      .runtime()
      .then((status) => {
        if (alive) setEnabled(status.configured_enabled);
      })
      .catch(() => {
        if (alive) setFailed(true);
      });
    return () => {
      alive = false;
    };
  }, []);
  if (failed) return <p role="alert">{t('pool_scheduling.error_failed')}</p>;
  if (enabled === undefined) return <p role="status">{t('account_pools.loading')}</p>;
  if (enabled)
    return (
      <Navigate
        replace
        to={`/account-pools${params.get('pool') ? `?pool=${encodeURIComponent(params.get('pool')!)}` : ''}`}
      />
    );
  return children;
}
