import { apiClient } from './client';
import { isRecord } from '@/utils/helpers';

export type PoolRulePreset = 'default' | 'gpt-rpm-guard';

export type PoolRateLimit = {
  'per-account-rpm': number;
  burst?: number;
  'max-queued': number;
  'max-wait'?: string;
  'affinity-wait'?: string;
};

export type PoolPolicy = {
  'rule-preset'?: PoolRulePreset | '';
  selection: {
    algorithm: 'round-robin' | 'weighted-round-robin' | 'fill-first' | 'quota-aware';
    'fallback-algorithm'?: string;
    'soft-limit-percent'?: number;
    'max-quota-age'?: string;
  };
  affinity: { enabled: boolean; ttl: string; subagents: boolean; 'rebind-on': string };
  retry: {
    'extra-rounds': number;
    'max-credentials-per-round': number;
    'max-attempts-total': number;
    'max-acquire-wait': string;
  };
  admission: { 'max-in-flight': number; 'max-queued': number };
  'rate-limit'?: PoolRateLimit;
  tiers: {
    id: string;
    priority: number;
    members: { 'credential-ref': string; weight: number }[];
  }[];
  'unlisted-members': 'disabled' | 'fallback';
};
export type PoolExperiment = {
  id?: string;
  mode: 'off' | 'shadow' | 'canary';
  'baseline-revision'?: number;
  'candidate-policy'?: PoolPolicy;
  percentage?: number;
  'min-samples'?: number;
  'min-observation'?: string;
};
export type PoolScheduling = {
  'instance-id': string;
  revision: number;
  'policy-revision': number;
  'active-policy': PoolPolicy;
  experiment: PoolExperiment;
};
export type SchedulingMember = {
  ref: string;
  id: string;
  name: string;
  provider: string;
  source: string;
  disabled: boolean;
  unavailable?: boolean;
  cooldown_seconds?: number;
  tier_id?: string;
  priority?: number;
  weight?: number;
  quota_state: 'unsupported' | 'unknown' | 'stale' | 'fresh';
  quota_observed_at?: string;
  in_flight: number;
  rpm_used?: number;
  rpm_limit?: number;
  rpm_reset_seconds?: number;
};
export type PoolMetrics = {
  selections: number;
  comparable: number;
  agreements: number;
  differences: number;
  attempts: number;
  successful_attempts: number;
  failed_attempts: number;
  quota_fallback: number;
  rpm_rejected?: number;
  since: string;
  window_start: string;
  window_end: string;
  in_flight: number;
  queued: number;
  rpm_queued?: number;
  rpm_used_total?: number;
  rpm_capacity_total?: number;
  scope: string;
};
export type PoolDecisionCandidate = {
  ref: string;
  status: string;
  tier_id?: string;
  priority: number;
  weight: number;
  rpm_used: number;
  rpm_limit: number;
  in_flight: number;
  cooldown_seconds?: number;
};
export type PoolDecisionDetail = {
  algorithm: string;
  effective_algorithm?: string;
  selection_mode: string;
  affinity: string;
  bound_ref?: string;
  tier_id?: string;
  priority: number;
  weight: number;
  rpm_used: number;
  rpm_limit: number;
  in_flight: number;
  queued_ms?: number;
  tried_count?: number;
  total_members: number;
  eligible_in_tier: number;
  excluded_summary?: Record<string, number>;
  candidates?: PoolDecisionCandidate[];
  candidates_truncated?: boolean;
};
export type PoolDecision = {
  id: number;
  timestamp: string;
  model: string;
  policy_revision: number;
  experiment_id?: string;
  arm: string;
  actual?: string;
  shadow?: string;
  comparable: boolean;
  candidates: number;
  reason: string;
  detail?: PoolDecisionDetail;
};
export type PoolWorkspace = {
  id: string;
  name: string;
  enabled: boolean;
  isolation_enabled?: boolean;
  legacy: boolean;
  drift: boolean;
  storage_writable: boolean;
  effective_revision: number;
  scheduling: PoolScheduling | null;
  suggested_policy: PoolPolicy;
  members: SchedulingMember[];
  models: string[];
  metrics: PoolMetrics;
  experiment_metrics: [PoolMetrics, PoolMetrics, PoolMetrics];
  recent: PoolDecision[];
};
export type WorkspaceSnapshot = {
  workspace: PoolWorkspace;
  pending_operations: { operation_id: string; revision: number }[];
  etag: string;
};
export type PoolOperation = {
  operation_id: string;
  state: 'pending' | 'effective' | 'saved_disabled' | 'superseded' | 'failed' | 'not_committed';
  target_revision: number;
  persisted_revision: number;
  effective_revision: number;
};
export type PoolRevision = {
  operation_id: string;
  instance_id: string;
  kind: string;
  state: string;
  created_at: string;
  revision: number;
  policy_revision: number;
  algorithm: string;
};
export type PoolExplainCandidate = {
  ref: string;
  reason: string;
  status?: string;
  tier_id?: string;
  priority: number;
  weight: number;
  rpm_used?: number;
  rpm_limit?: number;
  rpm_reset_seconds?: number;
  in_flight?: number;
  cooldown_seconds?: number;
  quota_state?: string;
  selected?: boolean;
};
export type PoolExplanation = {
  snapshot_at: string;
  algorithm?: string;
  effective_algorithm?: string;
  selection_mode?: string;
  would_select?: string;
  selected_tier_id?: string;
  selected_priority?: number;
  selected_weight?: number;
  selected_rpm_used?: number;
  selected_rpm_limit?: number;
  eligible_in_tier?: number;
  total_members?: number;
  excluded_summary?: Record<string, number>;
  reason: string;
  candidate_count: number;
  truncated: boolean;
  candidates: PoolExplainCandidate[];
};
export type PolicyDraft = {
  instance: string;
  base: WorkspaceSnapshot;
  policy: PoolPolicy;
  candidate: PoolPolicy;
};

export function normalizePolicy(policy: PoolPolicy): PoolPolicy {
  const next = structuredClone(policy);
  if (!next['rule-preset'] || next['rule-preset'] === 'default') {
    delete next['rule-preset'];
  }
  if (next.selection.algorithm !== 'quota-aware') {
    delete next.selection['fallback-algorithm'];
    delete next.selection['soft-limit-percent'];
    delete next.selection['max-quota-age'];
  }
  const rl = next['rate-limit'];
  if (
    !rl ||
    (rl['per-account-rpm'] <= 0 &&
      (!rl.burst || rl.burst <= 0) &&
      rl['max-queued'] <= 0 &&
      (!rl['max-wait'] || rl['max-wait'] === '0s') &&
      (!rl['affinity-wait'] || rl['affinity-wait'] === '0s'))
  ) {
    next['rate-limit'] = { 'per-account-rpm': 0, 'max-queued': 0 };
  } else {
    const cleanRL: PoolRateLimit = {
      'per-account-rpm': rl['per-account-rpm'] || 0,
      'max-queued': rl['max-queued'] || 0,
    };
    if (rl.burst !== undefined && rl.burst > 0) {
      cleanRL.burst = rl.burst;
    }
    if (rl['max-wait'] && rl['max-wait'].trim() !== '') {
      cleanRL['max-wait'] = rl['max-wait'].trim();
    }
    if (rl['affinity-wait'] && rl['affinity-wait'].trim() !== '') {
      cleanRL['affinity-wait'] = rl['affinity-wait'].trim();
    }
    next['rate-limit'] = cleanRL;
  }
  next.tiers = Array.isArray(next.tiers)
    ? next.tiers.map((tier) => ({
        id: tier.id,
        priority: tier.priority,
        members: Array.isArray(tier.members)
          ? tier.members.map((member) => ({
              'credential-ref': member['credential-ref'],
              weight: member.weight,
            }))
          : [],
      }))
    : [];
  return next;
}

export function makePolicyDraft(snapshot: WorkspaceSnapshot): PolicyDraft {
  return {
    instance: snapshot.workspace.scheduling?.['instance-id'] ?? '',
    base: snapshot,
    policy: normalizePolicy(snapshot.workspace.suggested_policy),
    candidate: normalizePolicy(
      snapshot.workspace.scheduling?.experiment['candidate-policy'] ??
        snapshot.workspace.suggested_policy
    ),
  };
}
export const defaultGPTRPMGuardRateLimit: PoolRateLimit = {
  'per-account-rpm': 8,
  burst: 2,
  'max-queued': 64,
  'max-wait': '15s',
  'affinity-wait': '3s',
};

export function effectiveRulePreset(policy: PoolPolicy): PoolRulePreset {
  if (policy['rule-preset'] === 'gpt-rpm-guard') return 'gpt-rpm-guard';
  return 'default';
}

export function applyRulePreset(policy: PoolPolicy, preset: PoolRulePreset): PoolPolicy {
  const next = structuredClone(policy);
  if (preset === 'gpt-rpm-guard') {
    const current = next['rate-limit'];
    const rpm =
      current && current['per-account-rpm'] > 0
        ? current['per-account-rpm']
        : defaultGPTRPMGuardRateLimit['per-account-rpm'];
    const burst =
      current && current['per-account-rpm'] > 0 && current.burst !== undefined
        ? Math.min(current.burst, rpm)
        : Math.min(defaultGPTRPMGuardRateLimit.burst ?? 0, rpm);
    next['rule-preset'] = 'gpt-rpm-guard';
    next['rate-limit'] = {
      'per-account-rpm': rpm,
      burst,
      'max-queued':
        current && current['per-account-rpm'] > 0
          ? current['max-queued']
          : defaultGPTRPMGuardRateLimit['max-queued'],
      'max-wait':
        current && current['per-account-rpm'] > 0 && current['max-wait']
          ? current['max-wait']
          : defaultGPTRPMGuardRateLimit['max-wait'],
      'affinity-wait':
        current && current['per-account-rpm'] > 0 && current['affinity-wait'] !== undefined
          ? current['affinity-wait']
          : defaultGPTRPMGuardRateLimit['affinity-wait'],
    };
    return next;
  }
  delete next['rule-preset'];
  next['rate-limit'] = { 'per-account-rpm': 0, 'max-queued': 0 };
  return next;
}

function stableJSON(value: unknown): string {
  return JSON.stringify(value, (_key, entry: unknown) =>
    isRecord(entry)
      ? Object.fromEntries(
          Object.keys(entry)
            .sort()
            .map((key) => [key, entry[key]])
        )
      : entry
  );
}

export const samePolicy = (a: PoolPolicy, b: PoolPolicy) =>
  stableJSON(normalizePolicy(a)) === stableJSON(normalizePolicy(b));

export const policyIsDirty = (draft: PolicyDraft) =>
  !samePolicy(draft.policy, draft.base.workspace.suggested_policy);
export const candidateIsDirty = (draft: PolicyDraft) =>
  !samePolicy(
    draft.candidate,
    draft.base.workspace.scheduling?.experiment['candidate-policy'] ??
      draft.base.workspace.suggested_policy
  );
export function draftIsDirty(draft: PolicyDraft): boolean {
  return policyIsDirty(draft) || candidateIsDirty(draft);
}
// Readback acknowledges only values that were saved; unrelated edits survive.
export function reconcilePublishedDraft(
  draft: PolicyDraft | undefined,
  next: WorkspaceSnapshot,
  publishedKind?: 'policy' | 'experiment' | 'promotions' | 'rollbacks'
): PolicyDraft {
  const refreshed = makePolicyDraft(next);
  if (!draft) return refreshed;
  if (draft.instance && draft.instance !== refreshed.instance) return draft;
  const keepPolicy =
    publishedKind === 'experiment'
      ? policyIsDirty(draft)
      : publishedKind === undefined && policyIsDirty(draft);
  const keepCandidate =
    publishedKind === 'policy' || publishedKind === 'rollbacks'
      ? candidateIsDirty(draft)
      : publishedKind === undefined && candidateIsDirty(draft);
  if (keepPolicy) refreshed.policy = normalizePolicy(draft.policy);
  if (keepCandidate) refreshed.candidate = normalizePolicy(draft.candidate);
  return refreshed;
}
export function refreshPolicyDraft(
  draft: PolicyDraft | undefined,
  next: WorkspaceSnapshot
): PolicyDraft {
  // A refresh never silently changes the reviewed baseline of an edited draft.
  return draft && draftIsDirty(draft) ? draft : makePolicyDraft(next);
}
export function operationConfirmed(op: PoolOperation, snapshot: WorkspaceSnapshot): boolean {
  const saved = snapshot.workspace.scheduling?.revision;
  const inactive = !snapshot.workspace.enabled || snapshot.workspace.isolation_enabled === false;
  return (
    op.persisted_revision === op.target_revision &&
    saved === op.target_revision &&
    ((op.state === 'effective' && snapshot.workspace.effective_revision === saved) ||
      (op.state === 'saved_disabled' && inactive))
  );
}
export function movePolicyMember(policy: PoolPolicy, ref: string, tierID: string): PoolPolicy {
  const next = structuredClone(policy);
  const previous = next.tiers
    .flatMap((tier) => tier.members)
    .find((member) => member['credential-ref'] === ref);
  next.tiers.forEach((tier) => {
    tier.members = tier.members.filter((member) => member['credential-ref'] !== ref);
  });
  next.tiers
    .find((tier) => tier.id === tierID)
    ?.members.push(previous ?? { 'credential-ref': ref, weight: 1 });
  return next;
}

const durationUnits: Record<string, number> = {
  ns: 1e-6,
  us: 1e-3,
  µs: 1e-3,
  μs: 1e-3,
  ms: 1,
  s: 1000,
  m: 60_000,
  h: 3_600_000,
};

export function parseGoDurationMs(raw: string): number | null {
  const text = raw.trim();
  if (!text) return null;
  if (text === '0') return 0;
  const pattern = /(\d+(?:\.\d+)?)(ns|us|µs|μs|ms|s|m|h)/g;
  let total = 0;
  let matched = 0;
  for (const part of text.matchAll(pattern)) {
    if (part.index !== matched) return null;
    const amount = Number(part[1]);
    const scale = durationUnits[part[2]];
    if (!Number.isFinite(amount) || scale === undefined) return null;
    total += amount * scale;
    matched += part[0].length;
  }
  return matched === text.length ? total : null;
}

export type PolicyFieldErrors = Record<string, string>;

export function validatePolicyDraftClient(
  policy: PoolPolicy,
  members: SchedulingMember[],
  options?: { isLivePolicy?: boolean; currentLiveAlgorithm?: string }
): PolicyFieldErrors {
  const errors: PolicyFieldErrors = {};
  const isInt = (value: number, min: number, max: number) =>
    Number.isInteger(value) && value >= min && value <= max;

  if (
    options?.isLivePolicy &&
    policy.selection.algorithm === 'quota-aware' &&
    options.currentLiveAlgorithm !== 'quota-aware'
  ) {
    errors['selection.algorithm'] = 'error_quota_requires_experiment';
  }
  if (policy.selection.algorithm === 'quota-aware') {
    const soft = policy.selection['soft-limit-percent'] ?? 0;
    if (!Number.isFinite(soft) || soft <= 0 || soft > 100) {
      errors['selection.soft-limit-percent'] = 'validation_soft_limit';
    }
    const age = parseGoDurationMs(policy.selection['max-quota-age'] ?? '');
    if (age === null || age <= 0 || age > 24 * 3_600_000) {
      errors['selection.max-quota-age'] = 'validation_quota_age';
    }
  }
  const rl = policy['rate-limit'];
  const preset = effectiveRulePreset(policy);
  if (rl) {
    if (!isInt(rl['per-account-rpm'], preset === 'gpt-rpm-guard' ? 1 : 0, 100000)) {
      errors['rate-limit.per-account-rpm'] =
        preset === 'gpt-rpm-guard' ? 'validation_rpm_positive' : 'validation_int_range';
    }
    if (rl.burst !== undefined && rl.burst !== 0) {
      const maxBurst = rl['per-account-rpm'] > 0 ? rl['per-account-rpm'] : 0;
      if (maxBurst <= 0 || !isInt(rl.burst, 0, maxBurst)) {
        errors['rate-limit.burst'] = 'validation_int_range';
      }
    }
    if (!isInt(rl['max-queued'], 0, 10000)) {
      errors['rate-limit.max-queued'] = 'validation_int_range';
    }
    if (rl['max-wait'] !== undefined && rl['max-wait'].trim() !== '') {
      const waitMs = parseGoDurationMs(rl['max-wait']);
      if (waitMs === null || waitMs < 0 || waitMs > 5 * 60_000) {
        errors['rate-limit.max-wait'] = 'validation_wait_duration';
      }
    }
    if (rl['affinity-wait'] !== undefined && rl['affinity-wait'].trim() !== '') {
      const affMs = parseGoDurationMs(rl['affinity-wait']);
      if (affMs === null || affMs < 0 || affMs > 30_000) {
        errors['rate-limit.affinity-wait'] = 'validation_wait_duration';
      }
    }
  } else if (preset === 'gpt-rpm-guard') {
    errors['rate-limit.per-account-rpm'] = 'validation_rpm_positive';
  }

  const ttlMs = parseGoDurationMs(policy.affinity.ttl ?? '');
  if (ttlMs === null || ttlMs <= 0 || ttlMs > 7 * 24 * 3_600_000) {
    errors['affinity.ttl'] = 'validation_affinity_ttl';
  }
  if (!isInt(policy.retry['extra-rounds'], 0, 100)) {
    errors['retry.extra-rounds'] = 'validation_int_range';
  }
  if (!isInt(policy.retry['max-credentials-per-round'], 0, 10000)) {
    errors['retry.max-credentials-per-round'] = 'validation_int_range';
  }
  if (!isInt(policy.retry['max-attempts-total'], 1, 10000)) {
    errors['retry.max-attempts-total'] = 'validation_attempts_min';
  }
  const acquireWaitMs = parseGoDurationMs(policy.retry['max-acquire-wait'] ?? '');
  if (acquireWaitMs === null || acquireWaitMs < 0 || acquireWaitMs > 5 * 60_000) {
    errors['retry.max-acquire-wait'] = 'validation_wait_duration';
  }
  if (!isInt(policy.admission['max-in-flight'], 0, 100000)) {
    errors['admission.max-in-flight'] = 'validation_int_range';
  }
  if (!isInt(policy.admission['max-queued'], 0, 10000)) {
    errors['admission.max-queued'] = 'validation_int_range';
  }

  const refs = new Set(members.map((member) => member.ref));
  const missing = (policy.tiers ?? [])
    .flatMap((tier) => tier.members ?? [])
    .filter((member) => !refs.has(member['credential-ref']));
  if (missing.length > 0) {
    errors['tiers.missing'] = 'validation_missing_members';
  }
  return errors;
}

const safeCodes = new Set([
  'policy_conflict',
  'pool_state_unavailable',
  'invalid_policy',
  'invalid_candidate_policy',
  'invalid_experiment',
  'quota_requires_experiment',
  'experiment_baseline_changed',
  'experiment_evidence_insufficient',
  'experiment_not_ready',
  'quota_evidence_insufficient',
  'experiment_admission_mismatch',
  'storage_capability_unsupported',
  'pool_protocol_unsupported',
  'pool_audit_unavailable',
  'pool_audit_capacity_exhausted',
  'policy_persist_failed',
  'policy_activation_pending',
  'revision_not_found',
  'idempotency_conflict',
  'pool_not_found',
  'precondition_required',
]);

export function schedulingError(error: unknown): string {
  const item = error as { status?: number; apiCode?: string };
  if (item?.status === 412) return 'policy_conflict';
  return safeCodes.has(item?.apiCode ?? '') ? item.apiCode! : 'failed';
}

const safeDetailPattern =
  /^(invalid |policy |affinity\.|retry\.|admission\.|rate-limit\.|selection\.|gpt-rpm-guard |quota-aware |candidate |collected \d|atomic config |config directory |no space |failed to |enable independent |too many )/;

// Only surface short, secret-free server diagnostics matching known static validation/runtime phrasing.
export function schedulingErrorDetail(error: unknown): string {
  const item = error as {
    message?: string;
    apiCode?: string;
    data?: { message?: unknown };
  };
  const raw =
    typeof item?.data?.message === 'string'
      ? item.data.message.trim()
      : typeof item?.message === 'string'
        ? item.message.trim()
        : '';
  if (!raw || raw === item?.apiCode || raw.length > 180) return '';
  if (/sk-|bearer\s|token|secret|password|authorization/i.test(raw)) return '';
  return safeDetailPattern.test(raw) ? raw : '';
}

export function isBlockingSchedulingError(code: string): boolean {
  return (
    code === 'storage_capability_unsupported' ||
    code === 'pool_protocol_unsupported' ||
    code === 'pool_not_found'
  );
}

// Explicit server rejections (4xx, 501, or known non-commit 503 codes) did NOT leave an
// unknown in-flight write; only genuine transport failures or 202/502/504 need operation checks.
export function isUnconfirmedWriteFailure(error: unknown): boolean {
  const item = error as { status?: number; apiCode?: string };
  const status = item?.status;
  if (!status) return true;
  if (status >= 400 && status < 500) return false;
  if (status === 501) return false;
  if (
    status === 503 &&
    item?.apiCode &&
    [
      'policy_persist_failed',
      'pool_audit_unavailable',
      'pool_audit_capacity_exhausted',
      'pool_state_unavailable',
    ].includes(item.apiCode)
  ) {
    return false;
  }
  return true;
}

export type RpmTone = 'idle' | 'ok' | 'warn' | 'full';

export function rpmTone(used: number, limit: number): RpmTone {
  if (limit > 0) {
    if (used >= limit) return 'full';
    if (used / limit >= 0.75) return 'warn';
    return used > 0 ? 'ok' : 'idle';
  }
  return used > 0 ? 'ok' : 'idle';
}

export function poolSchedulingConnection() {
  const revision = apiClient.getConnectionRevision();
  const client = apiClient.captureConnection();
  const assertCurrent = () => {
    if (revision !== apiClient.getConnectionRevision()) throw new Error('connection_changed');
  };
  const path = (id: string) => {
    if (!/^[a-z][a-z0-9-]{0,47}$/.test(id)) throw new Error('invalid_pool');
    return `/account-pools/by-id/${id}`;
  };
  return {
    async workspace(id: string): Promise<WorkspaceSnapshot> {
      assertCurrent();
      const response = await client.getRaw(`${path(id)}/workspace`);
      assertCurrent();
      const etag = response.headers.etag;
      if (typeof etag !== 'string' || !etag) throw new Error('missing_etag');
      return { ...response.data, etag } as WorkspaceSnapshot;
    },
    async validate(id: string, policy: PoolPolicy) {
      assertCurrent();
      await client.post(`${path(id)}/policy/validate`, { policy: normalizePolicy(policy) });
      assertCurrent();
    },
    async publish(
      id: string,
      kind: 'policy' | 'experiment' | 'promotions' | 'rollbacks',
      body: unknown,
      etag: string,
      operationID: string
    ) {
      assertCurrent();
      if (!etag || !/^[0-9a-f-]{36}$/.test(operationID)) throw new Error('missing_precondition');
      const options = { headers: { 'If-Match': etag, 'Idempotency-Key': operationID } };
      const result =
        kind === 'policy' || kind === 'experiment'
          ? await client.put<PoolOperation>(`${path(id)}/${kind}`, body, options)
          : await client.post<PoolOperation>(`${path(id)}/${kind}`, body, options);
      assertCurrent();
      return result;
    },
    async operation(id: string, operationID: string) {
      assertCurrent();
      const result = await client.get<PoolOperation>(
        `${path(id)}/operations/${encodeURIComponent(operationID)}`
      );
      assertCurrent();
      return result;
    },
    async explain(id: string, model: string, policy?: PoolPolicy) {
      assertCurrent();
      const payload = policy ? { model, policy: normalizePolicy(policy) } : { model };
      const result = await client.post<PoolExplanation>(`${path(id)}/explain`, payload);
      assertCurrent();
      return result;
    },
    async revisions(id: string) {
      assertCurrent();
      const result = await client.get<{ items: PoolRevision[] }>(`${path(id)}/revisions`);
      assertCurrent();
      return result.items;
    },
    async revision(id: string, revision: number) {
      assertCurrent();
      const result = await client.get<{ policy: PoolPolicy }>(`${path(id)}/revisions/${revision}`);
      assertCurrent();
      return result.policy;
    },
  };
}
