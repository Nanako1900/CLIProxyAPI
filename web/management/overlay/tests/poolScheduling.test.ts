import { afterEach, expect, mock, spyOn, test } from 'bun:test';
import type { AxiosAdapter } from 'axios';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { readFileSync } from 'node:fs';
import i18n from '../src/i18n';
import { apiClient } from '../src/services/api/client';
import {
  applyRulePreset,
  draftIsDirty,
  effectiveRulePreset,
  policyIsDirty,
  candidateIsDirty,
  reconcilePublishedDraft,
  makePolicyDraft,
  refreshPolicyDraft,
  movePolicyMember,
  operationConfirmed,
  poolSchedulingConnection,
  schedulingError,
  type PoolPolicy,
  type WorkspaceSnapshot,
} from '../src/services/api/poolScheduling';
import { PolicyEditor } from '../src/features/poolScheduling/PolicyEditor';
import { Metrics } from '../src/features/poolScheduling/PoolSchedulingPage';

const policy: PoolPolicy = {
  selection: { algorithm: 'round-robin' },
  affinity: { enabled: true, ttl: '1h', subagents: true, 'rebind-on': 'quota' },
  retry: {
    'extra-rounds': 2,
    'max-credentials-per-round': 0,
    'max-attempts-total': 10,
    'max-acquire-wait': '0s',
  },
  admission: { 'max-in-flight': 4, 'max-queued': 8 },
  tiers: [
    { id: 'primary', priority: 10, members: [{ 'credential-ref': 'cred-a', weight: 2 }] },
    { id: 'backup', priority: 0, members: [] },
  ],
  'unlisted-members': 'disabled',
};
const snapshot = {
  etag: '"revision-1"',
  pending_operations: [],
  workspace: {
    id: 'pool-a',
    name: 'Pool A',
    enabled: true,
    legacy: false,
    drift: false,
    storage_writable: true,
    effective_revision: 1,
    suggested_policy: policy,
    scheduling: {
      'instance-id': 'instance-a',
      revision: 1,
      'policy-revision': 1,
      'active-policy': policy,
      experiment: { mode: 'off' },
    },
    members: [],
    models: [],
    recent: [],
    experiment_metrics: [{}, {}, {}],
    metrics: {},
  },
} as WorkspaceSnapshot;
afterEach(() => mock.restore());

test('refresh preserves an edited baseline and pool switching cannot mix drafts', () => {
  const draft = makePolicyDraft(snapshot);
  draft.policy.selection.algorithm = 'fill-first';
  expect(draftIsDirty(draft)).toBe(true);
  const newer = structuredClone(snapshot);
  newer.etag = '"revision-2"';
  newer.workspace.scheduling!.revision = 2;
  expect(refreshPolicyDraft(draft, newer)).toBe(draft);
  expect(draft.base.etag).toBe('"revision-1"');
  expect(snapshot.workspace.suggested_policy.selection.algorithm).toBe('round-robin');
  const other = makePolicyDraft(newer);
  expect(other.policy.selection.algorithm).toBe('round-robin');
  const replaced = structuredClone(snapshot);
  replaced.workspace.scheduling!['instance-id'] = 'instance-b';
  expect(refreshPolicyDraft(draft, replaced).instance).toBe('instance-a');
});

test('a policy move preserves weight, keeps one tier membership, and never edits the source', () => {
  const moved = movePolicyMember(policy, 'cred-a', 'backup');
  expect(moved.tiers[0].members).toHaveLength(0);
  expect(moved.tiers[1].members).toEqual([{ 'credential-ref': 'cred-a', weight: 2 }]);
  expect(policy.tiers[0].members).toHaveLength(1);
  expect(
    movePolicyMember(moved, 'cred-a', '').tiers.every((tier) => tier.members.length === 0)
  ).toBe(true);
});

test('success requires durable and runtime readback of the exact operation revision', () => {
  const operation = {
    operation_id: 'test',
    state: 'effective' as const,
    target_revision: 1,
    persisted_revision: 1,
    effective_revision: 1,
  };
  expect(operationConfirmed(operation, snapshot)).toBe(true);
  for (const state of ['pending', 'superseded', 'failed'] as const)
    expect(operationConfirmed({ ...operation, state }, snapshot)).toBe(false);
  const pending = structuredClone(snapshot);
  pending.workspace.effective_revision = 0;
  expect(operationConfirmed(operation, pending)).toBe(false);
  expect(operationConfirmed({ ...operation, persisted_revision: 2 }, snapshot)).toBe(false);
  pending.workspace.enabled = false;
  expect(operationConfirmed({ ...operation, state: 'saved_disabled' }, pending)).toBe(true);
});

function transport(adapter: AxiosAdapter) {
  apiClient.setConfig({ apiBase: 'https://original.invalid/cpa', managementKey: 'fixture-key' });
  const client = apiClient.captureConnection();
  spyOn(apiClient, 'captureConnection').mockReturnValue(client);
  const get = client.get.bind(client),
    raw = client.getRaw.bind(client),
    put = client.put.bind(client),
    post = client.post.bind(client);
  spyOn(client, 'get').mockImplementation((url, options) => get(url, { ...options, adapter }));
  spyOn(client, 'getRaw').mockImplementation((url, options) => raw(url, { ...options, adapter }));
  spyOn(client, 'put').mockImplementation((url, body, options) =>
    put(url, body, { ...options, adapter })
  );
  spyOn(client, 'post').mockImplementation((url, body, options) =>
    post(url, body, { ...options, adapter })
  );
  return poolSchedulingConnection();
}

test('publishing pins connection, ETag and idempotency key; conflicts never auto-retry', async () => {
  const calls: string[] = [];
  const key = '11111111-1111-4111-8111-111111111111';
  const connection = transport(async (request) => {
    calls.push(request.url!);
    expect(request.baseURL).toBe('https://original.invalid/cpa/v8/management');
    expect(request.headers.Authorization).toBe('Bearer fixture-key');
    if (request.method === 'put') {
      expect(request.headers['If-Match']).toBe(snapshot.etag);
      expect(request.headers['Idempotency-Key']).toBe(key);
      expect(JSON.parse(request.data)).toEqual({ policy });
      throw Object.assign(new Error('conflict'), { status: 412 });
    }
    return {
      data: snapshot,
      status: 200,
      statusText: 'OK',
      headers: { etag: snapshot.etag },
      config: request,
    };
  });
  await expect(
    connection.publish('pool-a', 'policy', { policy }, snapshot.etag, key)
  ).rejects.toThrow();
  expect(calls).toHaveLength(1);
  apiClient.setConfig({ apiBase: 'https://other.invalid', managementKey: 'second-key' });
  apiClient.setConfig({ apiBase: 'https://original.invalid/cpa', managementKey: 'fixture-key' });
  await expect(connection.operation('pool-a', key)).rejects.toThrow('connection_changed');
  expect(calls).toHaveLength(1);
});

test('a lost write response can be checked with the original operation key', async () => {
  const calls: string[] = [];
  const key = '11111111-1111-4111-8111-111111111111';
  const connection = transport(async (request) => {
    calls.push(`${request.method} ${request.url}`);
    if (request.method === 'put') throw new Error('connection_lost');
    return {
      data: { operation_id: key, state: 'effective' },
      status: 200,
      statusText: 'OK',
      headers: {},
      config: request,
    };
  });
  await expect(
    connection.publish('pool-a', 'policy', { policy }, snapshot.etag, key)
  ).rejects.toThrow();
  expect((await connection.operation('pool-a', key)).operation_id).toBe(key);
  expect(calls).toEqual([
    'put /account-pools/by-id/pool-a/policy',
    `get /account-pools/by-id/pool-a/operations/${key}`,
  ]);
});

test('policy form is accessible, preserves zero retry semantics, and does not invent quota', async () => {
  await i18n.changeLanguage('en');
  const html = renderToStaticMarkup(
    createElement(PolicyEditor, {
      policy,
      members: [
        {
          ref: 'cred-a',
          id: 'a',
          name: 'Kiro fixture',
          provider: 'kiro4cpa',
          source: 'plugin',
          disabled: false,
          quota_state: 'unsupported',
          in_flight: 0,
        },
      ],
      disabled: false,
      onChange: () => {},
    })
  );
  expect(html).toContain('Quota scheduling unavailable');
  expect(html).toContain('Accounts per round (0 = all)');
  expect(html).toContain('aria-label="Kiro fixture Weight"');
  expect(html).not.toContain('100% remaining');
  const metrics = renderToStaticMarkup(createElement(Metrics, { shadow: true }));
  expect(metrics).toContain('Comparable decisions');
  expect(metrics).not.toContain('success rate');

  const guardPolicy = applyRulePreset(policy, 'gpt-rpm-guard');
  expect(effectiveRulePreset(guardPolicy)).toBe('gpt-rpm-guard');
  expect(guardPolicy['rate-limit']).toEqual({
    'per-account-rpm': 8,
    burst: 2,
    'max-queued': 64,
    'max-wait': '15s',
    'affinity-wait': '3s',
  });
  expect(policy['rule-preset']).toBeUndefined();

  const guardHtml = renderToStaticMarkup(
    createElement(PolicyEditor, {
      policy: guardPolicy,
      members: [],
      disabled: false,
      onChange: () => {},
    })
  );
  expect(guardHtml).toContain('Rule preset');
  expect(guardHtml).toContain('Max RPM per account (0 = unlimited)');
  expect(guardHtml).toContain('Burst smoothing cap (0 = off)');
  expect(guardHtml).toContain('RPM queue capacity (0 = no queue)');
  expect(guardHtml).toContain('RPM max queue wait (e.g. 15s)');
  expect(guardHtml).toContain('Sticky session grace wait (e.g. 3s)');

  const resetPolicy = applyRulePreset(guardPolicy, 'default');
  expect(effectiveRulePreset(resetPolicy)).toBe('default');
  expect(resetPolicy['rule-preset']).toBeUndefined();
  expect(resetPolicy['rate-limit']).toEqual({ 'per-account-rpm': 0, 'max-queued': 0 });

  const rpmMetrics = renderToStaticMarkup(
    createElement(Metrics, {
      rpmEnabled: true,
      metrics: {
        selections: 10,
        comparable: 0,
        agreements: 0,
        differences: 0,
        attempts: 8,
        successful_attempts: 8,
        failed_attempts: 0,
        quota_fallback: 0,
        rpm_rejected: 2,
        since: '',
        window_start: '',
        window_end: '',
        in_flight: 1,
        queued: 0,
        rpm_queued: 3,
        scope: 'current_policy_revision',
      },
    })
  );
  expect(rpmMetrics).toContain('RPM queued');
  expect(rpmMetrics).toContain('RPM rejected');
});

test('all seven locales contain the same nonempty scheduling keys and error text is safe', () => {
  const locales = ['en', 'zh-CN', 'zh-TW', 'ru', 'vi', 'ko', 'tr'].map(
    (language) =>
      JSON.parse(readFileSync(`src/i18n/locales/${language}.json`, 'utf8')).pool_scheduling
  );
  for (const locale of locales) {
    expect(Object.keys(locale).sort()).toEqual(Object.keys(locales[0]).sort());
    expect(
      Object.values(locale).every((value) => typeof value === 'string' && value.length > 0)
    ).toBe(true);
  }
  expect(schedulingError({ status: 412, message: 'secret' })).toBe('policy_conflict');
  expect(schedulingError({ apiCode: 'raw token secret' })).toBe('failed');
});

test('publication readback retains unrelated live and candidate edits', () => {
  const draft = makePolicyDraft(snapshot);
  draft.policy.selection.algorithm = 'fill-first';
  draft.candidate.selection.algorithm = 'weighted-round-robin';
  const published = structuredClone(snapshot);
  published.etag = '"revision-2"';
  published.workspace.scheduling!.revision = 2;
  published.workspace.suggested_policy = structuredClone(draft.policy);
  published.workspace.scheduling!['active-policy'] = structuredClone(draft.policy);
  const afterPolicy = reconcilePublishedDraft(draft, published);
  expect(policyIsDirty(afterPolicy)).toBe(false);
  expect(candidateIsDirty(afterPolicy)).toBe(true);
  expect(afterPolicy.candidate.selection.algorithm).toBe('weighted-round-robin');
  const experiment = structuredClone(snapshot);
  experiment.workspace.scheduling!.experiment = {
    mode: 'shadow',
    'candidate-policy': structuredClone(draft.candidate),
  };
  const afterExperiment = reconcilePublishedDraft(draft, experiment);
  expect(policyIsDirty(afterExperiment)).toBe(true);
  expect(candidateIsDirty(afterExperiment)).toBe(false);
  expect(afterExperiment.policy.selection.algorithm).toBe('fill-first');
});

test('provider edits and key rotation preserve pool scheduling identities', async () => {
  const { providersApi } = await import('../src/services/api/providers');
  const { normalizeProviderGroups } = await import('../src/services/api/transformers');
  type ProviderKeyConfig = import('../src/types').ProviderKeyConfig;
  type OpenAIProviderConfig = import('../src/types').OpenAIProviderConfig;
  for (const family of ['codex', 'openai-compatibility'] as const) {
    let groups = [
      {
        name: 'fixture',
        'base-url': 'https://fixture.invalid',
        keys: [
          { 'api-key': 'old-fixture', 'pool-id': 'pool-a', 'scheduling-id': 'stable-identity' },
        ],
      },
    ];
    const get = spyOn(apiClient, 'get').mockImplementation(async () => ({
      'api-keys': { [family]: structuredClone(groups) },
    }));
    const put = spyOn(apiClient, 'put').mockImplementation(async (_path, body) => {
      groups = structuredClone(body) as typeof groups;
      return {};
    });
    if (family === 'codex') {
      const config = (normalizeProviderGroups(groups) as ProviderKeyConfig[])[0];
      await providersApi.updateCodexConfig(config.apiKey, config.baseUrl, {
        ...config,
        apiKey: 'new-fixture',
        weight: 2,
      });
    } else {
      const config = (normalizeProviderGroups(groups, true) as OpenAIProviderConfig[])[0];
      config.apiKeyEntries[0].apiKey = 'new-fixture';
      await providersApi.updateOpenAIProvider(config.name, 0, config);
    }
    expect(groups[0].keys[0]['api-key']).toBe('new-fixture');
    expect(groups[0].keys[0]['pool-id']).toBe('pool-a');
    expect(groups[0].keys[0]['scheduling-id']).toBe('stable-identity');
    get.mockRestore();
    put.mockRestore();
  }
});
