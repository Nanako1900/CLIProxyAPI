import { isRecord } from '@/utils/helpers';
import type { AuthFileRuntimeMetrics } from '@/types/authFile';

export type AuthFileRpmTone = 'idle' | 'ok' | 'warn' | 'full';

const GPT_RPM_PROVIDERS = new Set(['codex', 'openai', 'openai-compatibility', 'chatgpt']);

const readNonNegInt = (obj: Record<string, unknown>, ...keys: string[]): number | undefined => {
  for (const key of keys) {
    const val = obj[key];
    if (typeof val === 'number' && Number.isFinite(val)) {
      return Math.max(0, Math.floor(val));
    }
    if (typeof val === 'string' && val.trim()) {
      const parsed = Number(val.trim());
      if (Number.isFinite(parsed)) {
        return Math.max(0, Math.floor(parsed));
      }
    }
  }
  return undefined;
};

export const normalizeAuthFileRuntimeMetrics = (
  value: unknown
): AuthFileRuntimeMetrics | undefined => {
  if (!isRecord(value)) return undefined;
  const rpmUsed = readNonNegInt(value, 'rpm_used', 'rpmUsed');
  const rpmLimit = readNonNegInt(value, 'rpm_limit', 'rpmLimit');
  const inFlight = readNonNegInt(value, 'in_flight', 'inFlight');
  const rpmResetSeconds = readNonNegInt(value, 'rpm_reset_seconds', 'rpmResetSeconds');

  if (rpmUsed === undefined && rpmLimit === undefined && inFlight === undefined) {
    return undefined;
  }

  return {
    rpmUsed: rpmUsed ?? 0,
    rpmLimit: rpmLimit ?? 0,
    inFlight: inFlight ?? 0,
    ...(rpmResetSeconds && rpmResetSeconds > 0 ? { rpmResetSeconds } : {}),
  };
};

export const isGptRpmProvider = (providerKey: string): boolean => {
  const normalized = providerKey.trim().toLowerCase().replace(/_/g, '-');
  return GPT_RPM_PROVIDERS.has(normalized);
};

export const shouldShowAuthFileRpm = (
  providerKey: string,
  metrics?: AuthFileRuntimeMetrics
): boolean => {
  if (!metrics) return false;
  return isGptRpmProvider(providerKey) || metrics.rpmLimit > 0;
};

export const resolveAuthFileRpmTone = (metrics: AuthFileRuntimeMetrics): AuthFileRpmTone => {
  if (metrics.rpmLimit > 0) {
    if (metrics.rpmUsed >= metrics.rpmLimit) return 'full';
    if (metrics.rpmUsed / metrics.rpmLimit >= 0.75) return 'warn';
    if (metrics.rpmUsed > 0) return 'ok';
    return 'idle';
  }
  return metrics.rpmUsed > 0 ? 'ok' : 'idle';
};

export const computeAuthFileRpmPercent = (metrics: AuthFileRuntimeMetrics): number => {
  if (metrics.rpmLimit <= 0) return 0;
  return Math.min(100, Math.max(0, Math.round((metrics.rpmUsed / metrics.rpmLimit) * 100)));
};
