import { describe, expect, test } from 'bun:test';
import {
  formatAuthFileCost,
  formatCompactTokens,
  formatShortIsoDate,
  getCurrencySymbol,
  normalizeAuthFileUsageAccounting,
  parseCostAmount,
} from '../src/services/api/authFileSpending';
import en from '../src/i18n/locales/en.json';
import zhCN from '../src/i18n/locales/zh-CN.json';
import zhTW from '../src/i18n/locales/zh-TW.json';
import ko from '../src/i18n/locales/ko.json';
import ru from '../src/i18n/locales/ru.json';
import tr from '../src/i18n/locales/tr.json';
import vi from '../src/i18n/locales/vi.json';

describe('authFileSpending service', () => {
  test('normalizes snake_case backend usage_accounting payload', () => {
    const normalized = normalizeAuthFileUsageAccounting({
      account_uid: 'acc-123',
      currency: 'CNY',
      added_at: '2026-12-01T08:00:00Z',
      first_seen: '2026-12-01T09:00:00Z',
      last_seen: '2026-12-03T18:00:00Z',
      total_cost: '24.500000000000000000',
      output_cost: '20.000000000000000000',
      executions: 15,
      success: 14,
      failed: 1,
      input_tokens: 1500000,
      output_tokens: 1000000,
      reasoning_tokens: 200000,
      cache_read_tokens: 500000,
      cache_write_tokens: 100000,
      priced_events: 14,
      partial_events: 1,
      unpriced_events: 0,
      missing_usage_events: 0,
    });

    expect(normalized).toBeDefined();
    expect(normalized?.accountUid).toBe('acc-123');
    expect(normalized?.currency).toBe('CNY');
    expect(normalized?.addedAt).toBe('2026-12-01T08:00:00Z');
    expect(normalized?.totalCost).toBe('24.500000000000000000');
    expect(normalized?.outputCost).toBe('20.000000000000000000');
    expect(normalized?.executions).toBe(15);
    expect(normalized?.inputTokens).toBe(1500000);
    expect(normalized?.outputTokens).toBe(1000000);
    expect(normalized?.cacheReadTokens).toBe(500000);
    expect(normalized?.cacheWriteTokens).toBe(100000);
  });

  test('formats CNY and USD cost values across zero, small, and large ranges', () => {
    expect(getCurrencySymbol('CNY')).toBe('¥');
    expect(getCurrencySymbol('USD')).toBe('$');
    expect(parseCostAmount('24.5')).toBe(24.5);
    expect(parseCostAmount('invalid')).toBe(0);

    expect(formatAuthFileCost('0', 'CNY')).toBe('¥0.00');
    expect(formatAuthFileCost('24.5', 'CNY')).toBe('¥24.50');
    expect(formatAuthFileCost('0.0375', 'CNY')).toBe('¥0.0375');
    expect(formatAuthFileCost('0.00045', 'CNY')).toBe('¥0.00045');
    expect(formatAuthFileCost('12.34', 'USD')).toBe('$12.34');
  });

  test('formats compact token counts and short dates', () => {
    expect(formatCompactTokens(0)).toBe('0');
    expect(formatCompactTokens(850)).toBe('850');
    expect(formatCompactTokens(1500)).toBe('1.5K');
    expect(formatCompactTokens(2500000)).toBe('2.5M');
    expect(formatCompactTokens(1250000000)).toBe('1.25B');
    expect(formatShortIsoDate('2026-12-01T08:00:00Z')).toMatch(/^2026-12-0[12]$/);
    expect(formatShortIsoDate('')).toBe('');
  });

  test('provides auth file spending translations in all seven locales', () => {
    const requiredKeys = [
      'spending_label',
      'spending_since',
      'spending_tokens_short',
      'spending_tooltip',
    ];
    for (const locale of [en, zhCN, zhTW, ko, ru, tr, vi]) {
      const af = locale.auth_files as Record<string, string>;
      for (const key of requiredKeys) {
        expect(typeof af[key]).toBe('string');
        expect(af[key].trim().length).toBeGreaterThan(0);
      }
    }
  });
});
