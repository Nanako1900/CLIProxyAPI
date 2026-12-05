import { Fragment, useEffect, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { Input } from '@/components/ui/Input';
import { Select } from '@/components/ui/Select';
import { IconChevronDown, IconChevronUp } from '@/components/ui/icons';
import {
  poolSchedulingConnection,
  type PoolDecision,
  type PoolDecisionDetail,
  type PoolExplanation,
  type PoolPolicy,
  type PoolWorkspace,
  type SchedulingMember,
} from '@/services/api/poolScheduling';
import { RpmBadge } from './RpmBadge';
import styles from './PoolSchedulingPage.module.scss';

function memberLabel(members: SchedulingMember[], ref?: string): string {
  if (!ref) return '—';
  const found = members.find((member) => member.ref === ref);
  return found ? found.name : ref.slice(0, 14);
}

function tierDisplay(tierId: string | undefined, t: ReturnType<typeof useTranslation>['t']): string {
  if (!tierId) return '—';
  if (tierId === 'unlisted') return t('pool_scheduling.unlisted');
  return tierId;
}

function summarizeDecisionWhy(
  detail: PoolDecisionDetail | undefined,
  reason: string,
  members: SchedulingMember[],
  t: ReturnType<typeof useTranslation>['t']
): string {
  if (!detail) {
    return t(`pool_scheduling.reason_${reason}`, { defaultValue: reason });
  }
  const algName = t(`pool_scheduling.value_${detail.effective_algorithm || detail.algorithm}`, {
    defaultValue: detail.effective_algorithm || detail.algorithm,
  });
  const boundName = memberLabel(members, detail.bound_ref);
  switch (detail.selection_mode) {
    case 'affinity_hit':
      return t('pool_scheduling.why_affinity_hit');
    case 'affinity_spillover':
      return t('pool_scheduling.why_affinity_spillover', { bound: boundName, algorithm: algName });
    case 'affinity_rebind':
      return t('pool_scheduling.why_affinity_rebind', { bound: boundName, algorithm: algName });
    case 'rpm_queue_granted':
      return t('pool_scheduling.why_rpm_queue_granted', {
        seconds: Math.max(0.1, (detail.queued_ms ?? 0) / 1000).toFixed(1),
      });
    case 'rpm_spillover':
      return t('pool_scheduling.why_rpm_spillover', {
        saturated: detail.excluded_summary?.rpm_limited ?? 1,
        algorithm: algName,
      });
    case 'retry_failover':
      return t('pool_scheduling.why_retry_failover', {
        tried: detail.tried_count ?? 1,
        algorithm: algName,
      });
    case 'quota_best':
      return t('pool_scheduling.why_quota_best');
    case 'quota_fallback':
      return t('pool_scheduling.why_quota_fallback', { algorithm: algName });
    case 'only_candidate':
      return t('pool_scheduling.why_only_candidate', {
        tier: tierDisplay(detail.tier_id, t),
      });
    case 'policy_algorithm':
      return t('pool_scheduling.why_policy_algorithm', {
        algorithm: algName,
        count: detail.eligible_in_tier,
        tier: tierDisplay(detail.tier_id, t),
      });
    default:
      return t(`pool_scheduling.reason_${reason}`, { defaultValue: reason });
  }
}

function summarizeExplainWhy(
  result: PoolExplanation,
  t: ReturnType<typeof useTranslation>['t']
): string {
  if (!result.would_select) {
    return t(`pool_scheduling.reason_${result.reason}`, { defaultValue: result.reason });
  }
  const algName = t(`pool_scheduling.value_${result.effective_algorithm || result.algorithm}`, {
    defaultValue: result.effective_algorithm || result.algorithm || '',
  });
  switch (result.selection_mode) {
    case 'rpm_spillover':
      return t('pool_scheduling.why_rpm_spillover', {
        saturated: result.excluded_summary?.rpm_limited ?? 1,
        algorithm: algName,
      });
    case 'quota_best':
      return t('pool_scheduling.why_quota_best');
    case 'quota_fallback':
      return t('pool_scheduling.why_quota_fallback', { algorithm: algName });
    case 'only_candidate':
      return t('pool_scheduling.why_only_candidate', {
        tier: tierDisplay(result.selected_tier_id, t),
      });
    case 'policy_algorithm':
      return t('pool_scheduling.why_policy_algorithm', {
        algorithm: algName,
        count: result.eligible_in_tier ?? result.candidate_count,
        tier: tierDisplay(result.selected_tier_id, t),
      });
    default:
      return t(`pool_scheduling.reason_${result.reason}`, { defaultValue: result.reason });
  }
}

function statusBadgeClass(status: string): string {
  if (status === 'selected') return styles.traceSelected;
  if (status === 'rpm_limited' || status === 'cooldown' || status === 'unavailable') {
    return styles.traceBlocked;
  }
  if (status === 'runner_up' || status === 'eligible') return styles.traceRunnerUp;
  return styles.traceMuted;
}

function statusLabel(
  status: string,
  cooldownSeconds: number | undefined,
  t: ReturnType<typeof useTranslation>['t']
): string {
  if (status === 'cooldown' && cooldownSeconds && cooldownSeconds > 0) {
    return t('pool_scheduling.cooldown_in', { seconds: cooldownSeconds });
  }
  return t(`pool_scheduling.status_${status}`, {
    defaultValue: t(`pool_scheduling.reason_${status}`, { defaultValue: status }),
  });
}

function ExcludedPills({ summary }: { summary?: Record<string, number> }) {
  const { t } = useTranslation();
  if (!summary) return null;
  const entries = Object.entries(summary).filter(([, count]) => count > 0);
  if (!entries.length) return null;
  return (
    <div className={styles.pillRow}>
      {entries.map(([key, count]) => (
        <span key={key} className={`${styles.tracePill} ${statusBadgeClass(key)}`}>
          {statusLabel(key, undefined, t)} ×{count}
        </span>
      ))}
    </div>
  );
}

export function ExplainPanel({
  pool,
  policy,
  draftDirty,
  connection,
}: {
  pool: PoolWorkspace;
  policy: PoolPolicy;
  draftDirty: boolean;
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

  const runExplain = async () => {
    if (!model.trim() || busy) return;
    const request = ++generation.current;
    setBusy(true);
    setError(false);
    try {
      // When the draft matches the live policy, omit draft policy so the server clones the live rotation cursor.
      const next = await connection.explain(
        pool.id,
        model.trim(),
        draftDirty ? policy : undefined
      );
      if (alive.current && generation.current === request) setResult(next);
    } catch {
      if (alive.current && generation.current === request) setError(true);
    } finally {
      if (alive.current && generation.current === request) setBusy(false);
    }
  };

  return (
    <div className={styles.surface}>
      <div className={styles.sectionHeading}>
        <div>
          <h2>{t('pool_scheduling.explain')}</h2>
          <p>{t('pool_scheduling.explain_hint')}</p>
        </div>
        {draftDirty && <span className={styles.badge}>{t('pool_scheduling.explain_draft_mode')}</span>}
      </div>
      <div className={styles.explainBar}>
        {pool.models.length > 0 && (
          <label className={styles.field}>
            <span>{t('pool_scheduling.model')}</span>
            <Select
              ariaLabel={t('pool_scheduling.model')}
              value={pool.models.includes(model) ? model : '__custom__'}
              onChange={(value) => {
                if (value !== '__custom__') setModel(value);
              }}
              options={[
                ...pool.models.map((item) => ({ value: item, label: item })),
                ...(!pool.models.includes(model)
                  ? [{ value: '__custom__', label: model || t('pool_scheduling.custom_model') }]
                  : []),
              ]}
            />
          </label>
        )}
        <Input
          label={
            pool.models.length > 0 ? t('pool_scheduling.custom_model') : t('pool_scheduling.model')
          }
          value={model}
          placeholder="gpt-5.4 / claude-sonnet-4-6"
          onChange={(event) => {
            setModel(event.target.value);
            setResult(undefined);
          }}
        />
        <Button loading={busy} disabled={!model.trim() || busy} onClick={() => void runExplain()}>
          {t('pool_scheduling.run_explain')}
        </Button>
      </div>
      {error && (
        <p role="alert" className={styles.warning}>
          {t('pool_scheduling.error_failed')}
        </p>
      )}
      {result && (
        <div className={styles.stack}>
          <div
            className={`${styles.verdictCard} ${result.would_select ? styles.verdictSelected : styles.verdictBlocked}`}
          >
            <div className={styles.verdictMain}>
              <span className={styles.verdictLabel}>{t('pool_scheduling.would_select')}</span>
              <strong>{memberLabel(pool.members, result.would_select)}</strong>
              <p>{summarizeExplainWhy(result, t)}</p>
            </div>
            <div className={styles.verdictMeta}>
              {result.would_select && (
                <>
                  <RpmBadge
                    used={result.selected_rpm_used ?? 0}
                    limit={result.selected_rpm_limit ?? 0}
                    compact
                  />
                  {result.selected_tier_id && (
                    <span className={styles.badge}>
                      {tierDisplay(result.selected_tier_id, t)} · {t('pool_scheduling.priority')}{' '}
                      {result.selected_priority ?? 0}
                    </span>
                  )}
                </>
              )}
              <span className={styles.badge}>
                {t('pool_scheduling.eligible_ratio', {
                  eligible: result.candidate_count,
                  total: result.total_members ?? result.candidates.length,
                })}
              </span>
            </div>
          </div>
          <ExcludedPills summary={result.excluded_summary} />
          {result.candidates.length > 0 && (
            <div className={styles.tableScroll}>
              <table>
                <thead>
                  <tr>
                    <th>{t('pool_scheduling.tab_accounts')}</th>
                    <th>{t('pool_scheduling.status_col')}</th>
                    <th>{t('pool_scheduling.tiers')}</th>
                    <th>{t('pool_scheduling.rpm_col')}</th>
                    <th>{t('pool_scheduling.quota_col')}</th>
                  </tr>
                </thead>
                <tbody>
                  {result.candidates.map((candidate) => {
                    const status = candidate.status || candidate.reason;
                    return (
                      <tr
                        key={candidate.ref}
                        className={candidate.selected ? styles.selectedRow : undefined}
                      >
                        <td>
                          <strong>{memberLabel(pool.members, candidate.ref)}</strong>
                          <small>{candidate.ref.slice(0, 15)}</small>
                        </td>
                        <td>
                          <span className={`${styles.tracePill} ${statusBadgeClass(status)}`}>
                            {statusLabel(status, candidate.cooldown_seconds, t)}
                          </span>
                        </td>
                        <td>
                          {candidate.tier_id ? (
                            <>
                              {tierDisplay(candidate.tier_id, t)}
                              <small>
                                {t('pool_scheduling.priority')} {candidate.priority} ·{' '}
                                {t('pool_scheduling.weight')} {candidate.weight}
                              </small>
                            </>
                          ) : (
                            '—'
                          )}
                        </td>
                        <td>
                          <RpmBadge
                            used={candidate.rpm_used ?? 0}
                            limit={candidate.rpm_limit ?? 0}
                            resetSeconds={candidate.rpm_reset_seconds ?? 0}
                            inFlight={candidate.in_flight ?? 0}
                            compact
                          />
                        </td>
                        <td>
                          {candidate.quota_state
                            ? t(`pool_scheduling.quota_${candidate.quota_state}`, {
                                defaultValue: candidate.quota_state,
                              })
                            : '—'}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )}
          {result.truncated && <p className={styles.caption}>{t('pool_scheduling.truncated')}</p>}
        </div>
      )}
    </div>
  );
}

export function DecisionsPanel({ view }: { view: PoolWorkspace }) {
  const { t } = useTranslation();
  const [search, setSearch] = useState('');
  const [modeFilter, setModeFilter] = useState('*');
  const [expandedId, setExpandedId] = useState<number | null>(null);

  const items = [...view.recent].reverse();
  const filtered = items.filter((item) => {
    const mode = item.detail?.selection_mode || item.reason;
    if (modeFilter !== '*' && mode !== modeFilter) return false;
    if (!search.trim()) return true;
    const needle = search.trim().toLowerCase();
    const targetName = memberLabel(view.members, item.actual).toLowerCase();
    return (
      item.model.toLowerCase().includes(needle) ||
      targetName.includes(needle) ||
      mode.toLowerCase().includes(needle) ||
      item.reason.toLowerCase().includes(needle)
    );
  });

  const renderDetailDrawer = (item: PoolDecision) => {
    const detail = item.detail;
    if (!detail) {
      return <p className={styles.caption}>{t('pool_scheduling.trace_no_detail')}</p>;
    }
    return (
      <div className={styles.traceDrawer}>
        <div className={styles.traceHeader}>
          <div>
            <strong>{t('pool_scheduling.why_selected_title')}</strong>
            <p>{summarizeDecisionWhy(detail, item.reason, view.members, t)}</p>
          </div>
          <div className={styles.pillRow}>
            <span className={styles.badge}>
              {t('pool_scheduling.algorithm')}:{' '}
              {t(`pool_scheduling.value_${detail.effective_algorithm || detail.algorithm}`, {
                defaultValue: detail.effective_algorithm || detail.algorithm,
              })}
            </span>
            {detail.tier_id && (
              <span className={styles.badge}>
                {tierDisplay(detail.tier_id, t)} · {t('pool_scheduling.priority')} {detail.priority}
              </span>
            )}
            <span className={styles.badge}>
              {t('pool_scheduling.affinity')}:{' '}
              {t(`pool_scheduling.affinity_state_${detail.affinity}`, {
                defaultValue: detail.affinity,
              })}
            </span>
            {detail.bound_ref && (
              <span className={styles.badge}>
                {t('pool_scheduling.bound_account')}: {memberLabel(view.members, detail.bound_ref)}
              </span>
            )}
            {detail.queued_ms ? (
              <span className={styles.badge}>
                {t('pool_scheduling.queued_duration', {
                  seconds: (detail.queued_ms / 1000).toFixed(1),
                })}
              </span>
            ) : null}
          </div>
        </div>
        <ExcludedPills summary={detail.excluded_summary} />
        {detail.candidates && detail.candidates.length > 0 && (
          <div className={styles.tableScroll}>
            <table>
              <thead>
                <tr>
                  <th>{t('pool_scheduling.tab_accounts')}</th>
                  <th>{t('pool_scheduling.status_col')}</th>
                  <th>{t('pool_scheduling.tiers')}</th>
                  <th>{t('pool_scheduling.rpm_col')}</th>
                </tr>
              </thead>
              <tbody>
                {detail.candidates.map((cand) => (
                  <tr
                    key={`${item.id}-${cand.ref}`}
                    className={cand.status === 'selected' ? styles.selectedRow : undefined}
                  >
                    <td>
                      <strong>{memberLabel(view.members, cand.ref)}</strong>
                      <small>{cand.ref.slice(0, 15)}</small>
                    </td>
                    <td>
                      <span className={`${styles.tracePill} ${statusBadgeClass(cand.status)}`}>
                        {statusLabel(cand.status, cand.cooldown_seconds, t)}
                      </span>
                    </td>
                    <td>
                      {cand.tier_id ? (
                        <>
                          {tierDisplay(cand.tier_id, t)} · {t('pool_scheduling.priority')}{' '}
                          {cand.priority}
                        </>
                      ) : (
                        '—'
                      )}
                    </td>
                    <td>
                      <RpmBadge
                        used={cand.rpm_used}
                        limit={cand.rpm_limit}
                        inFlight={cand.in_flight}
                        compact
                      />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
        {detail.candidates_truncated && (
          <p className={styles.caption}>{t('pool_scheduling.trace_candidates_truncated')}</p>
        )}
      </div>
    );
  };

  return (
    <div className={styles.surface}>
      <div className={styles.sectionHeading}>
        <div>
          <h2>{t('pool_scheduling.tab_records')}</h2>
          <p>{t('pool_scheduling.records_hint')}</p>
        </div>
        <span className={styles.badge}>
          {filtered.length} / {items.length}
        </span>
      </div>
      <div className={styles.filterRow}>
        <Input
          label={t('pool_scheduling.search_decisions')}
          value={search}
          placeholder={t('pool_scheduling.search_decisions_placeholder')}
          onChange={(event) => setSearch(event.target.value)}
        />
        <label className={styles.field}>
          <span>{t('pool_scheduling.filter_reason')}</span>
          <Select
            ariaLabel={t('pool_scheduling.filter_reason')}
            value={modeFilter}
            onChange={setModeFilter}
            options={[
              { value: '*', label: t('pool_scheduling.all_reasons') },
              { value: 'affinity_hit', label: t('pool_scheduling.mode_affinity_hit') },
              { value: 'affinity_spillover', label: t('pool_scheduling.mode_affinity_spillover') },
              { value: 'rpm_spillover', label: t('pool_scheduling.mode_rpm_spillover') },
              { value: 'rpm_queue_granted', label: t('pool_scheduling.mode_rpm_queue_granted') },
              { value: 'retry_failover', label: t('pool_scheduling.mode_retry_failover') },
              { value: 'policy_algorithm', label: t('pool_scheduling.mode_policy_algorithm') },
              { value: 'rejected', label: t('pool_scheduling.mode_rejected') },
            ]}
          />
        </label>
      </div>
      <div className={styles.tableScroll}>
        <table>
          <thead>
            <tr>
              <th>{t('pool_scheduling.time')}</th>
              <th>{t('pool_scheduling.model')}</th>
              <th>{t('pool_scheduling.actual')}</th>
              <th>{t('pool_scheduling.rpm_col')}</th>
              <th>{t('pool_scheduling.why_col')}</th>
              <th>{t('pool_scheduling.trace_col')}</th>
            </tr>
          </thead>
          <tbody>
            {filtered.map((item) => {
              const isOpen = expandedId === item.id;
              const detail = item.detail;
              return (
                <Fragment key={item.id}>
                  <tr>
                    <td>
                      {new Date(item.timestamp).toLocaleTimeString()}
                      <small>
                        #{item.id} · v{item.policy_revision} · {t(`pool_scheduling.${item.arm}`)}
                      </small>
                    </td>
                    <td>
                      <code>{item.model}</code>
                    </td>
                    <td>
                      <strong>{memberLabel(view.members, item.actual)}</strong>
                      {detail?.tier_id && <small>{tierDisplay(detail.tier_id, t)}</small>}
                      {item.shadow && (
                        <small>
                          {t('pool_scheduling.shadow')}: {memberLabel(view.members, item.shadow)}
                        </small>
                      )}
                    </td>
                    <td>
                      {detail ? (
                        <RpmBadge
                          used={detail.rpm_used}
                          limit={detail.rpm_limit}
                          inFlight={detail.in_flight}
                          compact
                        />
                      ) : (
                        '—'
                      )}
                    </td>
                    <td>
                      <div className={styles.whyCell}>
                        <span>{summarizeDecisionWhy(detail, item.reason, view.members, t)}</span>
                        <ExcludedPills summary={detail?.excluded_summary} />
                      </div>
                    </td>
                    <td>
                      <Button
                        size="sm"
                        variant="ghost"
                        aria-expanded={isOpen}
                        onClick={() => setExpandedId(isOpen ? null : item.id)}
                      >
                        {isOpen ? (
                          <>
                            {t('pool_scheduling.hide_trace')} <IconChevronUp size={14} />
                          </>
                        ) : (
                          <>
                            {t('pool_scheduling.show_trace')} <IconChevronDown size={14} />
                          </>
                        )}
                      </Button>
                    </td>
                  </tr>
                  {isOpen && (
                    <tr className={styles.drawerRow}>
                      <td colSpan={6}>{renderDetailDrawer(item)}</td>
                    </tr>
                  )}
                </Fragment>
              );
            })}
          </tbody>
        </table>
      </div>
      {!filtered.length && <p className={styles.empty}>{t('pool_scheduling.no_samples')}</p>}
    </div>
  );
}
