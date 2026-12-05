import { apiClient } from './client';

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
  quota_state: 'unsupported' | 'unknown' | 'stale' | 'fresh';
  quota_observed_at?: string;
  in_flight: number;
  rpm_used?: number;
  rpm_limit?: number;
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
  scope: string;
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
};
export type PoolWorkspace = {
  id: string;
  name: string;
  enabled: boolean;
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
export type PoolExplanation = {
  snapshot_at: string;
  would_select?: string;
  reason: string;
  candidate_count: number;
  truncated: boolean;
  candidates: { ref: string; reason: string; priority: number; weight: number }[];
};
export type PolicyDraft = {
  instance: string;
  base: WorkspaceSnapshot;
  policy: PoolPolicy;
  candidate: PoolPolicy;
};
export function makePolicyDraft(snapshot: WorkspaceSnapshot): PolicyDraft {
  return {
    instance: snapshot.workspace.scheduling?.['instance-id'] ?? '',
    base: snapshot,
    policy: structuredClone(snapshot.workspace.suggested_policy),
    candidate: structuredClone(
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

export const samePolicy = (a: PoolPolicy, b: PoolPolicy) => JSON.stringify(a) === JSON.stringify(b);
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
  next: WorkspaceSnapshot
): PolicyDraft {
  const refreshed = makePolicyDraft(next);
  if (!draft) return refreshed;
  if (draft.instance && draft.instance !== refreshed.instance) return draft;
  if (policyIsDirty(draft)) refreshed.policy = structuredClone(draft.policy);
  if (candidateIsDirty(draft)) refreshed.candidate = structuredClone(draft.candidate);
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
  return (
    op.persisted_revision === op.target_revision &&
    saved === op.target_revision &&
    ((op.state === 'effective' && snapshot.workspace.effective_revision === saved) ||
      (op.state === 'saved_disabled' && !snapshot.workspace.enabled))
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

const safeCodes = new Set([
  'policy_conflict',
  'pool_state_unavailable',
  'invalid_policy',
  'invalid_candidate_policy',
  'experiment_baseline_changed',
  'experiment_evidence_insufficient',
  'experiment_not_ready',
  'quota_evidence_insufficient',
  'experiment_admission_mismatch',
  'storage_capability_unsupported',
  'pool_audit_unavailable',
  'pool_audit_capacity_exhausted',
  'policy_persist_failed',
  'policy_activation_pending',
  'revision_not_found',
  'idempotency_conflict',
]);
export function schedulingError(error: unknown): string {
  const item = error as { status?: number; apiCode?: string };
  if (item?.status === 412) return 'policy_conflict';
  return safeCodes.has(item?.apiCode ?? '') ? item.apiCode! : 'failed';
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
      await client.post(`${path(id)}/policy/validate`, { policy });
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
    async explain(id: string, model: string, policy: PoolPolicy) {
      assertCurrent();
      const result = await client.post<PoolExplanation>(`${path(id)}/explain`, { model, policy });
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
