import { isRecord } from '@/utils/helpers';
import type { AuthFileUsageAccounting } from '@/types/authFile';

const readStr = (obj: Record<string, unknown>, ...keys: string[]): string => {
  for (const key of keys) {
    const val = obj[key];
    if (typeof val === 'string' && val.trim()) {
      return val.trim();
    }
  }
  return '';
};

const readNum = (obj: Record<string, unknown>, ...keys: string[]): number => {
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
  return 0;
};

const readDecimalText = (obj: Record<string, unknown>, ...keys: string[]): string => {
  for (const key of keys) {
    const val = obj[key];
    if (typeof val === 'string' && val.trim()) {
      const parsed = Number(val.trim());
      if (Number.isFinite(parsed) && parsed >= 0) {
        return val.trim();
      }
    }
    if (typeof val === 'number' && Number.isFinite(val) && val >= 0) {
      return String(val);
    }
  }
  return '0';
};

export const normalizeAuthFileUsageAccounting = (
  value: unknown
): AuthFileUsageAccounting | undefined => {
  if (!isRecord(value)) return undefined;
  const accountUid = readStr(value, 'account_uid', 'accountUid');
  const currency = readStr(value, 'currency') || 'CNY';
  const totalCost = readDecimalText(value, 'total_cost', 'totalCost', 'total_usd', 'totalUsd');
  const outputCost = readDecimalText(value, 'output_cost', 'outputCost', 'output_usd', 'outputUsd');
  const addedAt = readStr(value, 'added_at', 'addedAt') || undefined;
  const firstSeen = readStr(value, 'first_seen', 'firstSeen') || undefined;
  const lastSeen = readStr(value, 'last_seen', 'lastSeen') || undefined;

  if (!accountUid && totalCost === '0' && !addedAt && readNum(value, 'executions') === 0) {
    return undefined;
  }

  return {
    accountUid: accountUid || undefined,
    currency,
    addedAt,
    firstSeen,
    lastSeen,
    totalCost,
    outputCost,
    executions: readNum(value, 'executions'),
    success: readNum(value, 'success'),
    failed: readNum(value, 'failed'),
    inputTokens: readNum(value, 'input_tokens', 'inputTokens'),
    outputTokens: readNum(value, 'output_tokens', 'outputTokens'),
    reasoningTokens: readNum(value, 'reasoning_tokens', 'reasoningTokens'),
    cacheReadTokens: readNum(value, 'cache_read_tokens', 'cacheReadTokens'),
    cacheWriteTokens: readNum(value, 'cache_write_tokens', 'cacheWriteTokens'),
    pricedEvents: readNum(value, 'priced_events', 'pricedEvents'),
    partialEvents: readNum(value, 'partial_events', 'partialEvents'),
    unpricedEvents: readNum(value, 'unpriced_events', 'unpricedEvents'),
    missingUsageEvents: readNum(value, 'missing_usage_events', 'missingUsageEvents'),
  };
};

export const getCurrencySymbol = (currency?: string): string => {
  const normalized = (currency || 'CNY').trim().toUpperCase();
  if (normalized === 'USD') return '$';
  if (normalized === 'EUR') return '€';
  return '¥';
};

export const parseCostAmount = (amount?: string | number): number => {
  if (typeof amount === 'number') {
    return Number.isFinite(amount) && amount >= 0 ? amount : 0;
  }
  if (typeof amount === 'string' && amount.trim()) {
    const parsed = Number(amount.trim());
    return Number.isFinite(parsed) && parsed >= 0 ? parsed : 0;
  }
  return 0;
};

export const formatAuthFileCost = (amount?: string | number, currency = 'CNY'): string => {
  const symbol = getCurrencySymbol(currency);
  const value = parseCostAmount(amount);
  if (value === 0) {
    return `${symbol}0.00`;
  }
  if (value >= 1) {
    return `${symbol}${value.toLocaleString(undefined, {
      minimumFractionDigits: 2,
      maximumFractionDigits: 2,
    })}`;
  }
  if (value >= 0.01) {
    return `${symbol}${value.toLocaleString(undefined, {
      minimumFractionDigits: 2,
      maximumFractionDigits: 4,
    })}`;
  }
  return `${symbol}${value.toLocaleString(undefined, {
    minimumFractionDigits: 4,
    maximumFractionDigits: 6,
  })}`;
};

export const formatCompactTokens = (tokens: number): string => {
  const safe = Number.isFinite(tokens) && tokens > 0 ? Math.floor(tokens) : 0;
  if (safe >= 1_000_000_000) {
    return `${(safe / 1_000_000_000).toFixed(2).replace(/\.?0+$/, '')}B`;
  }
  if (safe >= 1_000_000) {
    return `${(safe / 1_000_000).toFixed(2).replace(/\.?0+$/, '')}M`;
  }
  if (safe >= 1_000) {
    return `${(safe / 1_000).toFixed(1).replace(/\.0$/, '')}K`;
  }
  return String(safe);
};

export const formatShortIsoDate = (iso?: string): string => {
  if (!iso) return '';
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return '';
  const year = date.getFullYear();
  const month = String(date.getMonth() + 1).padStart(2, '0');
  const day = String(date.getDate()).padStart(2, '0');
  return `${year}-${month}-${day}`;
};
