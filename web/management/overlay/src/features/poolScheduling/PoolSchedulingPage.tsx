import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import { Link, Navigate, useSearchParams } from 'react-router-dom';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { Select } from '@/components/ui/Select';
import { Input } from '@/components/ui/Input';
import { Modal } from '@/components/ui/Modal';
import { useAuthStore, useConfigStore } from '@/stores';
import { useUnsavedChangesGuard } from '@/hooks/useUnsavedChangesGuard';
import {
  accountPoolsConnection,
  poolBaseURL,
  type PoolSnapshot,
  type PoolRuntime,
} from '@/services/api/accountPools';
import {
  poolSchedulingConnection,
  effectiveRulePreset,
  makePolicyDraft,
  refreshPolicyDraft,
  draftIsDirty,
  policyIsDirty,
  candidateIsDirty,
  reconcilePublishedDraft,
  operationConfirmed,
  schedulingError,
  samePolicy,
  type WorkspaceSnapshot,
  type PolicyDraft,
  type PoolPolicy,
  type PoolWorkspace,
  type PoolExplanation,
  type PoolRevision,
  type PoolMetrics,
} from '@/services/api/poolScheduling';
import { PoolRuntimeBanner } from '@/features/accountPools/PoolRuntimeBanner';
import { PolicyEditor } from './PolicyEditor';
import styles from './PoolSchedulingPage.module.scss';

const tabs = ['schedule', 'accounts', 'experiments', 'records', 'access'] as const;
type Tab = (typeof tabs)[number];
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
  const [params, setParams] = useSearchParams();
  const id = params.get('pool') ?? '';
  const tab = tabs.includes(params.get('tab') as Tab) ? (params.get('tab') as Tab) : 'schedule';
  const [connection] = useState(poolSchedulingConnection);
  const [admin] = useState(accountPoolsConnection);
  const [inventory, setInventory] = useState<PoolSnapshot>();
  const [runtime, setRuntime] = useState<PoolRuntime | null>(null);
  const [snapshots, setSnapshots] = useState<Record<string, WorkspaceSnapshot>>({});
  const [drafts, setDrafts] = useState<Record<string, PolicyDraft>>({});
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [notices, setNotices] = useState<Record<string, string>>({});
  const [pending, setPending] = useState<Record<string, string>>({});
  const [loadingPools, setLoadingPools] = useState<Record<string, boolean>>({});
  const loading = Boolean(loadingPools[id]);
  const [busy, setBusy] = useState(false);
  const [review, setReview] = useState<Review | null>(null);
  const alive = useRef(false);
  const mutation = useRef(false);
  const generation = useRef<Record<string, number>>({});
  const tabRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const dirty = Object.values(drafts).some(draftIsDirty);
  const snapshot = snapshots[id];
  const draft = drafts[id];
  const view = snapshot?.workspace;
  const instanceChanged = Boolean(
    view && draft && draft.instance !== (view.scheduling?.['instance-id'] ?? '')
  );
  const changed = Boolean(draft && draftIsDirty(draft));
  const conflict = Boolean(draft && snapshot && draft.base.etag !== snapshot.etag && changed);
  const disabled =
    !connected ||
    busy ||
    loading ||
    Boolean(pending[id]) ||
    [
      'failed',
      'pool_state_unavailable',
      'storage_capability_unsupported',
      'pool_audit_unavailable',
    ].includes(errors[id]) ||
    instanceChanged ||
    conflict ||
    Boolean(view?.drift) ||
    view?.storage_writable === false;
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
  useEffect(() => {
    alive.current = true;
    if (connected) {
      void Promise.all([admin.load(), admin.runtime()])
        .then(([next, status]) => {
          if (alive.current) {
            setInventory(next);
            setRuntime(status);
          }
        })
        .catch(() => {
          if (alive.current) setErrors((old) => ({ ...old, '': 'failed' }));
        });
    }
    return () => {
      alive.current = false;
      generation.current = {};
    };
  }, [admin, connected]);
  const load = useCallback(
    async (poolID: string, reset = false) => {
      const request = (generation.current[poolID] ?? 0) + 1;
      generation.current[poolID] = request;
      setLoadingPools((old) => ({ ...old, [poolID]: true }));
      try {
        const next = await connection.workspace(poolID);
        if (!alive.current || generation.current[poolID] !== request) return;
        setSnapshots((old) => ({ ...old, [poolID]: next }));
        setDrafts((old) => ({
          ...old,
          [poolID]: reset ? makePolicyDraft(next) : refreshPolicyDraft(old[poolID], next),
        }));
        setErrors((old) => ({ ...old, [poolID]: '' }));
        if (next.pending_operations.length)
          setPending((old) => ({ ...old, [poolID]: next.pending_operations[0].operation_id }));
        return next;
      } catch (failure) {
        if (alive.current && generation.current[poolID] === request)
          setErrors((old) => ({ ...old, [poolID]: schedulingError(failure) }));
      } finally {
        if (alive.current && generation.current[poolID] === request)
          setLoadingPools((old) => ({ ...old, [poolID]: false }));
      }
    },
    [connection]
  );
  useEffect(() => {
    if (id && connected) void load(id);
  }, [id, connected, load]);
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
  const stage = async (action: Omit<Review, 'pool' | 'etag' | 'id'>) => {
    if (!draft || disabled || !begin()) return;
    try {
      if (action.kind === 'rollbacks' && action.targetRevision !== undefined) {
        action = {
          ...action,
          before: draft.base.workspace.suggested_policy,
          after: await connection.revision(id, action.targetRevision),
        };
      }
      if (action.after) await connection.validate(id, action.after);
      if (alive.current) {
        setErrors((old) => ({ ...old, [id]: '' }));
        setReview({ ...action, pool: id, etag: draft.base.etag, id: crypto.randomUUID() });
      }
    } catch (failure) {
      if (alive.current) setErrors((old) => ({ ...old, [id]: schedulingError(failure) }));
    } finally {
      end();
    }
  };
  const verify = async (poolID: string, operationID: string) => {
    const op = await connection.operation(poolID, operationID);
    const next = await connection.workspace(poolID);
    if (!alive.current) return;
    setSnapshots((old) => ({ ...old, [poolID]: next }));
    if (operationConfirmed(op, next)) {
      setPending((old) => ({ ...old, [poolID]: '' }));
      setDrafts((old) => ({ ...old, [poolID]: reconcilePublishedDraft(old[poolID], next) }));
      setNotices((old) => ({ ...old, [poolID]: op.state }));
      setErrors((old) => ({ ...old, [poolID]: '' }));
      useConfigStore.getState().clearCache();
    } else if (op.state === 'superseded') {
      setPending((old) => ({ ...old, [poolID]: '' }));
      setErrors((old) => ({ ...old, [poolID]: 'policy_conflict' }));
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
      await verify(action.pool, action.id);
    } catch (failure) {
      const status = (failure as { status?: number }).status;
      if (alive.current) {
        if (status && status >= 400 && status < 500) {
          setPending((old) => ({ ...old, [action.pool]: '' }));
          setNotices((old) => ({ ...old, [action.pool]: '' }));
          setErrors((old) => ({ ...old, [action.pool]: schedulingError(failure) }));
        } else setNotices((old) => ({ ...old, [action.pool]: 'unconfirmed' }));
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
        setErrors((old) => ({
          ...old,
          [id]: status === 404 ? 'operation_unknown' : schedulingError(failure),
        }));
        if (status === 409) {
          setPending((old) => ({ ...old, [id]: '' }));
          setNotices((old) => ({ ...old, [id]: '' }));
        }
      }
    } finally {
      end();
    }
  };
  const choose = (poolID: string, nextTab: Tab = 'schedule') =>
    setParams(poolID ? { pool: poolID, tab: nextTab } : {});
  const edit = (field: 'policy' | 'candidate', next: PoolPolicy) =>
    setDrafts((old) => ({ ...old, [id]: { ...old[id], [field]: next } }));
  const adminLink = `/account-pools/manage${id ? `?pool=${encodeURIComponent(id)}` : ''}`;
  return (
    <main className={styles.page}>
      <header className={styles.heading}>
        <div>
          <span className={styles.eyebrow}>CPA / {t('pool_scheduling.title')}</span>
          <h1>{view?.name ?? t('pool_scheduling.overview')}</h1>
          <p>{t('pool_scheduling.description')}</p>
        </div>
        <div className={styles.actions}>
          <Link to={adminLink}>{t('pool_scheduling.manage')}</Link>
          <Button
            variant="secondary"
            disabled={!connected || busy || loading}
            onClick={() =>
              id
                ? void load(id)
                : void admin.load().then((next) => {
                    if (alive.current) setInventory(next);
                  })
            }
          >
            {t('account_pools.refresh')}
          </Button>
        </div>
      </header>
      <Select
        ariaLabel={t('account_pools.select_pool')}
        value={id}
        disabled={busy}
        onChange={(value) => choose(value)}
        options={[
          { value: '', label: t('pool_scheduling.overview') },
          ...(inventory?.draft.settings.pools ?? []).map((pool) => ({
            value: pool.id,
            label:
              pool.name +
              (drafts[pool.id] && draftIsDirty(drafts[pool.id])
                ? ` · ${t('pool_scheduling.unsaved')}`
                : ''),
          })),
        ]}
      />
      <PoolRuntimeBanner
        runtime={runtime}
        failed={false}
        savedEnabled={inventory?.draft.settings.enabled}
      />
      {!connected && (
        <p role="alert" className={styles.warning}>
          {t('account_pools.disconnected')}
        </p>
      )}
      {errors[id] && (
        <div role="alert" className={styles.warning}>
          {t(`pool_scheduling.error_${errors[id]}`)}
        </div>
      )}
      {notices[id] && (
        <p role="status" className={styles.note}>
          {t(`pool_scheduling.${notices[id]}`)}
        </p>
      )}
      {pending[id] && (
        <div className={styles.pending}>
          <span>{t('pool_scheduling.unconfirmed')}</span>
          <Button disabled={busy} variant="secondary" onClick={() => void recover()}>
            {t('pool_scheduling.check_operation')}
          </Button>
          {errors[id] === 'operation_unknown' && (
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
      )}
      {loading && <p role="status">{t('account_pools.loading')}</p>}
      {!id && inventory && (
        <>
          <div className={styles.poolGrid}>
            {inventory.draft.settings.pools.map((pool) => (
              <button className={styles.poolCard} key={pool.id} onClick={() => choose(pool.id)}>
                <span className={styles.cardTop}>
                  <strong>{pool.name}</strong>
                  <span className={styles.badge}>
                    {t(
                      pool.enabled ? 'account_pools.enabled_badge' : 'account_pools.disabled_badge'
                    )}
                  </span>
                </span>
                <code>/pools/{pool.id}</code>
                <span>
                  {t('account_pools.member_count', {
                    count: inventory.members.filter((member) => member.pool_id === pool.id).length,
                  })}
                </span>
                <span className={styles.cardAction}>{t('pool_scheduling.open')} →</span>
              </button>
            ))}
          </div>
          {!inventory.draft.settings.pools.length && (
            <div className={styles.empty}>
              {t('pool_scheduling.empty')} <Link to={adminLink}>{t('pool_scheduling.manage')}</Link>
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
      {view && draft && (
        <>
          <div className={styles.statusLine}>
            <code>/pools/{id}</code>
            <span className={styles.badge}>
              {t(view.enabled ? 'account_pools.enabled_badge' : 'account_pools.disabled_badge')}
            </span>
            <span>
              {t('pool_scheduling.revision', {
                saved: view.scheduling?.revision ?? 0,
                active: view.effective_revision,
              })}
            </span>
            {view.legacy && <span>{t('pool_scheduling.legacy')}</span>}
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
                }}
              >
                {t('pool_scheduling.rebase')}
              </Button>
            </div>
          )}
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
                <Metrics
                  metrics={view.metrics}
                  rpmEnabled={(view.suggested_policy['rate-limit']?.['per-account-rpm'] ?? 0) > 0}
                />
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
                    onChange={(next) => edit('policy', next)}
                  />
                </div>
                <Explain key={id} pool={view} policy={draft.policy} connection={connection} />
              </>
            )}
            {tab === 'accounts' && (
              <>
                <div className={styles.sectionHeading}>
                  <div>
                    <h2>{t('pool_scheduling.tab_accounts')}</h2>
                    <p>{t('pool_scheduling.members_hint')}</p>
                  </div>
                  <Link to={`${adminLink}&tab=members`}>{t('pool_scheduling.manage_members')}</Link>
                </div>
                <Members view={view} />
              </>
            )}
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
                        disabled || view.legacy || view.scheduling?.experiment.mode === 'canary'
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
            {tab === 'records' && (
              <>
                <Metrics
                  metrics={view.metrics}
                  rpmEnabled={(view.suggested_policy['rate-limit']?.['per-account-rpm'] ?? 0) > 0}
                />
                <Decisions view={view} />
              </>
            )}
            {tab === 'access' && <Access view={view} apiBase={apiBase} adminLink={adminLink} />}
          </section>
          {tab === 'schedule' && (policyIsDirty(draft) || view.legacy) && (
            <div className={styles.saveBar}>
              <div>
                <strong>{view.name}</strong>
                <span>
                  {t(view.legacy ? 'pool_scheduling.migration_hint' : 'pool_scheduling.unsaved')}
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
    </main>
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
  const values = shadow
    ? [
        ['samples', metrics?.selections ?? 0],
        ['comparable', metrics?.comparable ?? 0],
        ['differences', metrics?.differences ?? 0],
      ]
    : [
        ['attempts', metrics?.attempts ?? 0],
        ['failed_attempts', metrics?.failed_attempts ?? 0],
        ...(attemptsOnly
          ? []
          : [
              ['in_flight', metrics?.in_flight ?? 0],
              ['queued', metrics?.queued ?? 0],
              ...(rpmEnabled || (metrics?.rpm_queued ?? 0) > 0 || (metrics?.rpm_rejected ?? 0) > 0
                ? [
                    ['rpm_queued', metrics?.rpm_queued ?? 0],
                    ['rpm_rejected', metrics?.rpm_rejected ?? 0],
                  ]
                : []),
            ]),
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
function Members({ view }: { view: PoolWorkspace }) {
  const { t } = useTranslation();
  const [search, setSearch] = useState('');
  const [limit, setLimit] = useState(40);
  const members = view.members.filter((member) =>
    `${member.name} ${member.provider}`.toLowerCase().includes(search.toLowerCase())
  );
  return (
    <>
      <Input
        label={t('account_pools.search')}
        value={search}
        onChange={(event) => {
          setSearch(event.target.value);
          setLimit(40);
        }}
      />
      <div className={styles.accountList}>
        {members.slice(0, limit).map((member) => (
          <div key={member.ref} className={styles.accountRow}>
            <div className={styles.identity}>
              <strong>{member.name}</strong>
              <small>
                {member.provider} · {member.source} · {member.ref.slice(0, 13)}
              </small>
            </div>
            <span>
              {t(`pool_scheduling.quota_${member.quota_state}`)}
              <small>
                {member.quota_observed_at && !member.quota_observed_at.startsWith('0001')
                  ? new Date(member.quota_observed_at).toLocaleString()
                  : '—'}
              </small>
            </span>
            <span className={styles.badge}>
              {member.disabled
                ? t('account_pools.disabled_badge')
                : [
                    `${t('pool_scheduling.in_flight')} ${member.in_flight}`,
                    ...(member.rpm_limit && member.rpm_limit > 0
                      ? [
                          t('pool_scheduling.rpm_usage', {
                            used: member.rpm_used ?? 0,
                            limit: member.rpm_limit,
                          }),
                        ]
                      : []),
                  ].join(' · ')}
            </span>
          </div>
        ))}
      </div>
      {!members.length && <p className={styles.empty}>{t('pool_scheduling.empty_members')}</p>}
      {members.length > limit && (
        <Button variant="secondary" onClick={() => setLimit(limit + 40)}>
          {t('pool_scheduling.more')}
        </Button>
      )}
    </>
  );
}
function Explain({
  pool,
  policy,
  connection,
}: {
  pool: PoolWorkspace;
  policy: PoolPolicy;
  connection: ReturnType<typeof poolSchedulingConnection>;
}) {
  const { t } = useTranslation();
  const [model, setModel] = useState(pool.models[0] ?? '');
  const [result, setResult] = useState<PoolExplanation>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(false);
  const alive = useRef(true);
  const generation = useRef(0);
  useEffect(() => {
    generation.current++;
    setResult(undefined);
    setError(false);
    setBusy(false);
  }, [model, policy, pool.effective_revision]);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  return (
    <details className={styles.advanced}>
      <summary>{t('pool_scheduling.explain')}</summary>
      <p>{t('pool_scheduling.explain_hint')}</p>
      <div className={styles.actions}>
        <Input
          label={t('pool_scheduling.model')}
          value={model}
          onChange={(event) => {
            setModel(event.target.value);
            setResult(undefined);
          }}
        />
        <Button
          disabled={!model || busy}
          onClick={async () => {
            const request = ++generation.current;
            setBusy(true);
            setError(false);
            try {
              const next = await connection.explain(pool.id, model, policy);
              if (alive.current && generation.current === request) setResult(next);
            } catch {
              if (alive.current && generation.current === request) setError(true);
            } finally {
              if (alive.current && generation.current === request) setBusy(false);
            }
          }}
        >
          {t('pool_scheduling.explain')}
        </Button>
      </div>
      {error && <p role="alert">{t('pool_scheduling.error_failed')}</p>}
      {result && (
        <div className={styles.stack}>
          <p>
            {t('pool_scheduling.would_select')}:{' '}
            <strong>
              {pool.members.find((member) => member.ref === result.would_select)?.name ?? '—'}
            </strong>
          </p>
          <p>
            {t(`pool_scheduling.reason_${result.reason}`)} · {result.candidate_count}
          </p>
          <ul>
            {result.candidates.map((candidate) => (
              <li key={candidate.ref}>
                {pool.members.find((member) => member.ref === candidate.ref)?.name ?? candidate.ref}{' '}
                — {t(`pool_scheduling.reason_${candidate.reason}`)}
              </li>
            ))}
          </ul>
          {result.truncated && <p>{t('pool_scheduling.truncated')}</p>}
        </div>
      )}
    </details>
  );
}
function Decisions({ view }: { view: PoolWorkspace }) {
  const { t } = useTranslation();
  return (
    <div className={styles.surface}>
      <h2>{t('pool_scheduling.tab_records')}</h2>
      <p className={styles.caption}>{t('pool_scheduling.records_hint')}</p>
      <div className={styles.tableScroll}>
        <table>
          <thead>
            <tr>
              {['time', 'model', 'arm', 'actual', 'shadow', 'reason'].map((key) => (
                <th key={key}>{t(`pool_scheduling.${key}`)}</th>
              ))}
            </tr>
          </thead>
          <tbody>
            {[...view.recent].reverse().map((item) => (
              <tr key={item.id}>
                <td>
                  {new Date(item.timestamp).toLocaleTimeString()}
                  <small>
                    #{item.id} · v{item.policy_revision}
                  </small>
                </td>
                <td>{item.model}</td>
                <td>{t(`pool_scheduling.${item.arm}`)}</td>
                <td>
                  {view.members.find((member) => member.ref === item.actual)?.name ??
                    item.actual ??
                    '—'}
                </td>
                <td>
                  {view.members.find((member) => member.ref === item.shadow)?.name ??
                    item.shadow ??
                    '—'}
                </td>
                <td>{t(`pool_scheduling.reason_${item.reason}`)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {!view.recent.length && <p className={styles.empty}>{t('pool_scheduling.no_samples')}</p>}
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
  adminLink,
}: {
  view: PoolWorkspace;
  apiBase: string;
  adminLink: string;
}) {
  const { t } = useTranslation();
  return (
    <div className={styles.surface}>
      <h2>{t('pool_scheduling.tab_access')}</h2>
      {['openai', 'anthropic', 'gemini'].map((protocol) => (
        <div className={styles.endpoint} key={protocol}>
          <strong>{protocol}</strong>
          <code>{poolBaseURL(apiBase, view.id, protocol)}</code>
        </div>
      ))}
      <p className={styles.note}>{t('pool_scheduling.capabilities')}</p>
      <div className={styles.actions}>
        <Link to={adminLink}>{t('pool_scheduling.manage')}</Link>
        <Link to={`${adminLink}&tab=access`}>{t('account_pools.access')}</Link>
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
    const entries: Record<string, string | number | boolean> = {};
    entries['rule-preset'] = effectiveRulePreset(policy);
    for (const group of ['selection', 'affinity', 'retry', 'admission'] as const) {
      for (const [key, value] of Object.entries(policy[group])) entries[`${group}.${key}`] = value;
    }
    if (policy['rate-limit']) {
      for (const [key, value] of Object.entries(policy['rate-limit'])) {
        if (value !== undefined) entries[`rate-limit.${key}`] = value;
      }
    }
    entries.unlisted = policy['unlisted-members'];
    for (const tier of policy.tiers) {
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
