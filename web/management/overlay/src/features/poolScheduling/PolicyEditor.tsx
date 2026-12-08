import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { Input } from '@/components/ui/Input';
import { Select } from '@/components/ui/Select';
import { ToggleSwitch } from '@/components/ui/ToggleSwitch';
import {
  applyRulePreset,
  effectiveRulePreset,
  movePolicyMember,
  type PolicyFieldErrors,
  type PoolPolicy,
  type PoolRateLimit,
  type PoolRulePreset,
  type SchedulingMember,
} from '@/services/api/poolScheduling';
import { RpmBadge } from './RpmBadge';
import styles from './PoolSchedulingPage.module.scss';

const advancedErrorPrefixes = ['affinity.', 'retry.', 'admission.'];

export function PolicyEditor({
  policy,
  members,
  disabled,
  fieldErrors = {},
  onSwitchToExperiment,
  onChange,
}: {
  policy: PoolPolicy;
  members: SchedulingMember[];
  disabled: boolean;
  fieldErrors?: PolicyFieldErrors;
  onSwitchToExperiment?: () => void;
  onChange: (next: PoolPolicy) => void;
}) {
  const { t } = useTranslation();
  const [search, setSearch] = useState('');
  const [limit, setLimit] = useState(30);
  const weighted =
    policy.selection.algorithm === 'weighted-round-robin' ||
    (policy.selection.algorithm === 'quota-aware' &&
      policy.selection['fallback-algorithm'] === 'weighted-round-robin');
  const rulePreset = effectiveRulePreset(policy);
  const rateLimit: PoolRateLimit = policy['rate-limit'] ?? {
    'per-account-rpm': 0,
    burst: 0,
    'max-queued': 0,
    'max-wait': '0s',
    'affinity-wait': '0s',
  };
  const showRateLimit = rulePreset === 'gpt-rpm-guard' || rateLimit['per-account-rpm'] > 0;
  const hasAdvancedError = Object.keys(fieldErrors).some((key) =>
    advancedErrorPrefixes.some((prefix) => key.startsWith(prefix))
  );

  const errText = (key: string) =>
    fieldErrors[key] ? t(`pool_scheduling.${fieldErrors[key]}`) : undefined;

  const updateRateLimit = (patch: Partial<PoolRateLimit>) => {
    const next: PoolRateLimit = {
      'per-account-rpm': rateLimit['per-account-rpm'],
      ...(rateLimit.burst !== undefined ? { burst: rateLimit.burst } : {}),
      'max-queued': rateLimit['max-queued'],
      ...(rateLimit['max-wait'] ? { 'max-wait': rateLimit['max-wait'] } : {}),
      ...(rateLimit['affinity-wait'] ? { 'affinity-wait': rateLimit['affinity-wait'] } : {}),
      ...patch,
    };
    if (next['per-account-rpm'] > 0 && next.burst !== undefined && next.burst > next['per-account-rpm']) {
      next.burst = next['per-account-rpm'];
    }
    if (next.burst === 0) delete next.burst;
    if (next['max-wait'] === '') delete next['max-wait'];
    if (next['affinity-wait'] === '') delete next['affinity-wait'];
    onChange({ ...policy, 'rate-limit': next });
  };
  const field = (
    label: string,
    value: string,
    options: string[],
    change: (value: string) => void,
    errorKey?: string
  ) => (
    <label className={styles.field}>
      <span>{t(`pool_scheduling.${label}`)}</span>
      <Select
        ariaLabel={t(`pool_scheduling.${label}`)}
        value={value}
        disabled={disabled}
        ariaInvalid={errorKey && fieldErrors[errorKey] ? true : undefined}
        onChange={change}
        options={options.map((item) => ({ value: item, label: t(`pool_scheduling.value_${item}`) }))}
      />
      {errorKey && errText(errorKey) && <div className="error-box">{errText(errorKey)}</div>}
    </label>
  );
  const numberField = (
    label: string,
    value: number,
    max: number,
    change: (value: number) => void,
    min = 0,
    errorKey?: string
  ) => (
    <Input
      type="number"
      label={t(`pool_scheduling.${label}`)}
      value={Number.isFinite(value) ? value : ''}
      min={min}
      max={max}
      step={1}
      disabled={disabled}
      error={errorKey ? errText(errorKey) : undefined}
      onChange={(event) => {
        const raw = event.target.value;
        change(raw === '' ? 0 : Number(raw));
      }}
    />
  );
  const tierFor = (ref: string) =>
    policy.tiers.find((tier) => tier.members.some((item) => item['credential-ref'] === ref));
  const refs = new Set(members.map((member) => member.ref));
  const missing = policy.tiers
    .flatMap((tier) => tier.members)
    .filter((member) => !refs.has(member['credential-ref']));
  const filtered = members.filter((member) =>
    `${member.name} ${member.provider} ${member.id}`.toLowerCase().includes(search.toLowerCase())
  );

  return (
    <div className={styles.stack}>
      <div className={styles.formGrid}>
        {field('rule_preset', rulePreset, ['default', 'gpt-rpm-guard'], (value) =>
          onChange(applyRulePreset(policy, value as PoolRulePreset))
        )}
        {field(
          'algorithm',
          policy.selection.algorithm,
          ['round-robin', 'weighted-round-robin', 'fill-first', 'quota-aware'],
          (algorithm) =>
            onChange({
              ...policy,
              selection: {
                ...policy.selection,
                algorithm: algorithm as PoolPolicy['selection']['algorithm'],
                ...(algorithm === 'quota-aware'
                  ? {
                      'fallback-algorithm': policy.selection['fallback-algorithm'] ?? 'round-robin',
                      'soft-limit-percent': policy.selection['soft-limit-percent'] ?? 90,
                      'max-quota-age': policy.selection['max-quota-age'] ?? '5m',
                    }
                  : {}),
              },
            }),
          'selection.algorithm'
        )}
        {field('unlisted', policy['unlisted-members'], ['disabled', 'fallback'], (value) =>
          onChange({ ...policy, 'unlisted-members': value as 'disabled' | 'fallback' })
        )}
        {showRateLimit && (
          <>
            {numberField(
              'per_account_rpm',
              rateLimit['per-account-rpm'],
              100000,
              (value) => updateRateLimit({ 'per-account-rpm': value }),
              rulePreset === 'gpt-rpm-guard' ? 1 : 0,
              'rate-limit.per-account-rpm'
            )}
            {numberField(
              'rpm_burst',
              rateLimit.burst ?? 0,
              Math.max(1, rateLimit['per-account-rpm']),
              (value) => updateRateLimit({ burst: value }),
              0,
              'rate-limit.burst'
            )}
            {numberField(
              'rpm_max_queued',
              rateLimit['max-queued'],
              10000,
              (value) => updateRateLimit({ 'max-queued': value }),
              0,
              'rate-limit.max-queued'
            )}
            <Input
              label={t('pool_scheduling.rpm_max_wait')}
              value={rateLimit['max-wait'] ?? '0s'}
              disabled={disabled}
              error={errText('rate-limit.max-wait')}
              onChange={(event) => updateRateLimit({ 'max-wait': event.target.value })}
            />
            <Input
              label={t('pool_scheduling.rpm_affinity_wait')}
              value={rateLimit['affinity-wait'] ?? '0s'}
              disabled={disabled}
              error={errText('rate-limit.affinity-wait')}
              onChange={(event) => updateRateLimit({ 'affinity-wait': event.target.value })}
            />
          </>
        )}
        {policy.selection.algorithm === 'quota-aware' && (
          <>
            {field(
              'fallback',
              policy.selection['fallback-algorithm'] ?? 'round-robin',
              ['round-robin', 'weighted-round-robin', 'fill-first'],
              (value) =>
                onChange({
                  ...policy,
                  selection: { ...policy.selection, 'fallback-algorithm': value },
                })
            )}
            {numberField(
              'soft_limit',
              policy.selection['soft-limit-percent'] ?? 90,
              100,
              (value) =>
                onChange({
                  ...policy,
                  selection: { ...policy.selection, 'soft-limit-percent': value },
                }),
              1,
              'selection.soft-limit-percent'
            )}
            <Input
              label={t('pool_scheduling.quota_age')}
              value={policy.selection['max-quota-age'] ?? '5m'}
              disabled={disabled}
              error={errText('selection.max-quota-age')}
              onChange={(event) =>
                onChange({
                  ...policy,
                  selection: { ...policy.selection, 'max-quota-age': event.target.value },
                })
              }
            />
          </>
        )}
      </div>
      {fieldErrors['selection.algorithm'] === 'error_quota_requires_experiment' &&
        onSwitchToExperiment && (
          <div className={styles.pending} role="status">
            <span>{t('pool_scheduling.error_quota_requires_experiment')}</span>
            <Button variant="secondary" size="sm" onClick={onSwitchToExperiment}>
              {t('pool_scheduling.open_in_experiments')}
            </Button>
          </div>
        )}
      {showRateLimit && <p className={styles.note}>{t('pool_scheduling.rpm_hint')}</p>}
      {policy.selection.algorithm === 'quota-aware' && (
        <p className={styles.note}>{t('pool_scheduling.quota_hint')}</p>
      )}
      <div className={styles.sectionHeading}>
        <div>
          <h3>{t('pool_scheduling.tiers')}</h3>
          <p>{t('pool_scheduling.tiers_hint')}</p>
        </div>
        <Button
          variant="secondary"
          disabled={disabled || policy.tiers.length >= 128}
          onClick={() => {
            const priority = Math.max(0, ...policy.tiers.map((tier) => tier.priority)) + 10;
            onChange({
              ...policy,
              tiers: [
                ...policy.tiers,
                { id: `tier-${crypto.randomUUID().slice(0, 8)}`, priority, members: [] },
              ],
            });
          }}
        >
          {t('pool_scheduling.add_tier')}
        </Button>
      </div>
      <div className={styles.tierList}>
        {policy.tiers.map((tier) => (
          <div key={tier.id} className={styles.tier}>
            <code>{tier.id}</code>
            <Input
              type="number"
              label={t('pool_scheduling.priority')}
              value={tier.priority}
              min={-1000000}
              max={1000000}
              disabled={disabled}
              onChange={(event) =>
                onChange({
                  ...policy,
                  tiers: policy.tiers.map((item) =>
                    item.id === tier.id ? { ...item, priority: Number(event.target.value) } : item
                  ),
                })
              }
            />
            <span>{t('account_pools.member_count', { count: tier.members.length })}</span>
            <Button
              variant="ghost"
              disabled={disabled || tier.members.length > 0}
              onClick={() =>
                onChange({ ...policy, tiers: policy.tiers.filter((item) => item.id !== tier.id) })
              }
            >
              {t('pool_scheduling.remove_tier')}
            </Button>
          </div>
        ))}
      </div>
      <Input
        label={t('account_pools.search')}
        value={search}
        onChange={(event) => {
          setSearch(event.target.value);
          setLimit(30);
        }}
      />
      <div className={styles.accountList}>
        {filtered.slice(0, limit).map((member) => {
          const tier = tierFor(member.ref);
          const weight =
            tier?.members.find((item) => item['credential-ref'] === member.ref)?.weight ?? 1;
          return (
            <div key={member.ref} className={styles.accountRow}>
              <div className={styles.identity}>
                <strong>{member.name}</strong>
                <small>
                  {member.provider} · {t(`pool_scheduling.quota_${member.quota_state}`)} ·{' '}
                  {member.ref.slice(0, 13)}
                </small>
                <RpmBadge
                  used={member.rpm_used ?? 0}
                  limit={member.rpm_limit ?? 0}
                  resetSeconds={member.rpm_reset_seconds ?? 0}
                  inFlight={member.in_flight}
                  disabled={member.disabled}
                  unavailable={member.unavailable}
                  cooldownSeconds={member.cooldown_seconds}
                  compact
                />
              </div>
              <Select
                ariaLabel={`${member.name} ${t('pool_scheduling.tiers')}`}
                value={tier?.id ?? ''}
                disabled={disabled}
                options={[
                  { value: '', label: t('pool_scheduling.unlisted') },
                  ...policy.tiers.map((item) => ({
                    value: item.id,
                    label: `${item.id} · ${item.priority}`,
                  })),
                ]}
                onChange={(value) => onChange(movePolicyMember(policy, member.ref, value))}
              />
              <Input
                type="number"
                label={t('pool_scheduling.weight')}
                aria-label={`${member.name} ${t('pool_scheduling.weight')}`}
                value={weight}
                min={0}
                max={1000000}
                disabled={disabled || !tier || !weighted}
                onChange={(event) =>
                  onChange({
                    ...policy,
                    tiers: policy.tiers.map((item) => ({
                      ...item,
                      members: item.members.map((entry) =>
                        entry['credential-ref'] === member.ref
                          ? { ...entry, weight: Number(event.target.value) }
                          : entry
                      ),
                    })),
                  })
                }
              />
            </div>
          );
        })}
      </div>
      {filtered.length > limit && (
        <Button variant="secondary" onClick={() => setLimit(limit + 30)}>
          {t('pool_scheduling.more')}
        </Button>
      )}
      {missing.length > 0 && (
        <div role="alert" className={styles.warning}>
          <p>{t('pool_scheduling.missing_members', { count: missing.length })}</p>
          <Button
            variant="secondary"
            disabled={disabled}
            onClick={() =>
              onChange({
                ...policy,
                tiers: policy.tiers.map((tier) => ({
                  ...tier,
                  members: tier.members.filter((member) => refs.has(member['credential-ref'])),
                })),
              })
            }
          >
            {t('pool_scheduling.remove_missing')}
          </Button>
        </div>
      )}
      <details className={styles.advanced} open={hasAdvancedError || undefined}>
        <summary>{t('pool_scheduling.advanced')}</summary>
        <div className={styles.formGrid}>
          <ToggleSwitch
            label={t('pool_scheduling.affinity')}
            checked={policy.affinity.enabled}
            disabled={disabled}
            onChange={(enabled) =>
              onChange({ ...policy, affinity: { ...policy.affinity, enabled } })
            }
          />
          <Input
            label={t('pool_scheduling.affinity_ttl')}
            value={policy.affinity.ttl}
            disabled={disabled}
            error={errText('affinity.ttl')}
            onChange={(event) =>
              onChange({ ...policy, affinity: { ...policy.affinity, ttl: event.target.value } })
            }
          />
          {field('rebind', policy.affinity['rebind-on'], ['any', 'quota', 'never'], (value) =>
            onChange({ ...policy, affinity: { ...policy.affinity, 'rebind-on': value } })
          )}
          <ToggleSwitch
            label={t('pool_scheduling.subagents')}
            checked={policy.affinity.subagents}
            disabled={disabled}
            onChange={(subagents) =>
              onChange({ ...policy, affinity: { ...policy.affinity, subagents } })
            }
          />
          {numberField(
            'extra_rounds',
            policy.retry['extra-rounds'],
            100,
            (value) => onChange({ ...policy, retry: { ...policy.retry, 'extra-rounds': value } }),
            0,
            'retry.extra-rounds'
          )}
          {numberField(
            'max_credentials',
            policy.retry['max-credentials-per-round'],
            10000,
            (value) =>
              onChange({
                ...policy,
                retry: { ...policy.retry, 'max-credentials-per-round': value },
              }),
            0,
            'retry.max-credentials-per-round'
          )}
          {numberField(
            'max_attempts',
            policy.retry['max-attempts-total'],
            10000,
            (value) =>
              onChange({ ...policy, retry: { ...policy.retry, 'max-attempts-total': value } }),
            1,
            'retry.max-attempts-total'
          )}
          <Input
            label={t('pool_scheduling.acquire_wait')}
            value={policy.retry['max-acquire-wait']}
            disabled={disabled}
            error={errText('retry.max-acquire-wait')}
            onChange={(event) =>
              onChange({
                ...policy,
                retry: { ...policy.retry, 'max-acquire-wait': event.target.value },
              })
            }
          />
          {numberField(
            'max_in_flight',
            policy.admission['max-in-flight'],
            100000,
            (value) =>
              onChange({ ...policy, admission: { ...policy.admission, 'max-in-flight': value } }),
            0,
            'admission.max-in-flight'
          )}
          {numberField(
            'max_queued',
            policy.admission['max-queued'],
            10000,
            (value) =>
              onChange({ ...policy, admission: { ...policy.admission, 'max-queued': value } }),
            0,
            'admission.max-queued'
          )}
        </div>
        <p className={styles.note}>{t('pool_scheduling.retry_hint')}</p>
      </details>
    </div>
  );
}
