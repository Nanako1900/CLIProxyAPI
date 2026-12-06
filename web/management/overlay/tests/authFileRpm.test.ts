import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import {
  computeAuthFileRpmPercent,
  isGptRpmProvider,
  normalizeAuthFileRuntimeMetrics,
  resolveAuthFileRpmTone,
  shouldShowAuthFileRpm,
} from '../src/services/api/authFileRpm';
import { normalizeAuthFilesResponse } from '../src/services/api/authFiles';
import en from '../src/i18n/locales/en.json';
import zhCN from '../src/i18n/locales/zh-CN.json';
import zhTW from '../src/i18n/locales/zh-TW.json';
import ko from '../src/i18n/locales/ko.json';
import ru from '../src/i18n/locales/ru.json';
import tr from '../src/i18n/locales/tr.json';
import vi from '../src/i18n/locales/vi.json';

describe('authFileRpm service', () => {
  test('normalizes backend snake_case runtime_metrics payload', () => {
    const limited = normalizeAuthFileRuntimeMetrics({
      rpm_used: 6,
      rpm_limit: 8,
      rpm_reset_seconds: 14,
      in_flight: 2,
    });
    expect(limited).toEqual({
      rpmUsed: 6,
      rpmLimit: 8,
      rpmResetSeconds: 14,
      inFlight: 2,
    });

    const idle = normalizeAuthFileRuntimeMetrics({
      rpm_used: 0,
      rpm_limit: 0,
      in_flight: 0,
    });
    expect(idle).toEqual({
      rpmUsed: 0,
      rpmLimit: 0,
      inFlight: 0,
    });

    expect(normalizeAuthFileRuntimeMetrics(null)).toBeUndefined();
    expect(normalizeAuthFileRuntimeMetrics({})).toBeUndefined();
  });

  test('propagates runtime_metrics through normalizeAuthFilesResponse', () => {
    const res = normalizeAuthFilesResponse({
      observed_at: '2026-12-06T00:00:00Z',
      files: [
        {
          name: 'codex-1.json',
          provider: 'codex',
          runtime_metrics: {
            rpm_used: 3,
            rpm_limit: 8,
            in_flight: 1,
          },
        },
      ],
    });
    expect(res.files[0]?.runtimeMetrics).toEqual({
      rpmUsed: 3,
      rpmLimit: 8,
      inFlight: 1,
    });
  });

  test('displays RPM for GPT/Codex accounts or any RPM-limited account', () => {
    expect(isGptRpmProvider('codex')).toBe(true);
    expect(isGptRpmProvider('openai')).toBe(true);
    expect(isGptRpmProvider('openai_compatibility')).toBe(true);
    expect(isGptRpmProvider('chatgpt')).toBe(true);
    expect(isGptRpmProvider('claude')).toBe(false);

    const unlimited = { rpmUsed: 0, rpmLimit: 0, inFlight: 0 };
    const limited = { rpmUsed: 2, rpmLimit: 8, inFlight: 0 };
    expect(shouldShowAuthFileRpm('codex', unlimited)).toBe(true);
    expect(shouldShowAuthFileRpm('claude', unlimited)).toBe(false);
    expect(shouldShowAuthFileRpm('claude', limited)).toBe(true);
    expect(shouldShowAuthFileRpm('codex', undefined)).toBe(false);
  });

  test('computes RPM tones and fill percentages accurately', () => {
    expect(resolveAuthFileRpmTone({ rpmUsed: 0, rpmLimit: 8, inFlight: 0 })).toBe('idle');
    expect(resolveAuthFileRpmTone({ rpmUsed: 3, rpmLimit: 8, inFlight: 0 })).toBe('ok');
    expect(resolveAuthFileRpmTone({ rpmUsed: 6, rpmLimit: 8, inFlight: 0 })).toBe('warn');
    expect(resolveAuthFileRpmTone({ rpmUsed: 8, rpmLimit: 8, inFlight: 0 })).toBe('full');
    expect(resolveAuthFileRpmTone({ rpmUsed: 0, rpmLimit: 0, inFlight: 0 })).toBe('idle');
    expect(resolveAuthFileRpmTone({ rpmUsed: 4, rpmLimit: 0, inFlight: 0 })).toBe('ok');

    expect(computeAuthFileRpmPercent({ rpmUsed: 4, rpmLimit: 8, inFlight: 0 })).toBe(50);
    expect(computeAuthFileRpmPercent({ rpmUsed: 12, rpmLimit: 8, inFlight: 0 })).toBe(100);
    expect(computeAuthFileRpmPercent({ rpmUsed: 4, rpmLimit: 0, inFlight: 0 })).toBe(0);
  });

  test('places RPM row directly below spending row and enables 2s auto-refresh', () => {
    const cardSource = readFileSync(
      new URL('../src/features/authFiles/components/AuthFileCard.tsx', import.meta.url),
      'utf8'
    );
    const spendingIdx = cardSource.indexOf('styles.spendingRow');
    const rpmIdx = cardSource.indexOf('styles.rpmRow');
    const metaIdx = cardSource.indexOf('styles.metaRow');
    expect(spendingIdx).toBeGreaterThan(-1);
    expect(rpmIdx).toBeGreaterThan(spendingIdx);
    expect(metaIdx).toBeGreaterThan(rpmIdx);

    const pageSource = readFileSync(
      new URL('../src/features/authFiles/AuthFilesPage.tsx', import.meta.url),
      'utf8'
    );
    expect(pageSource).toContain('AUTO_REFRESH_INTERVAL_MS = 2_000');
    expect(pageSource).toContain('silent: true');
    expect(pageSource).toContain('visibilitychange');

    const headerSource = readFileSync(
      new URL('../src/features/authFiles/components/VaultHeader.tsx', import.meta.url),
      'utf8'
    );
    expect(headerSource).toContain('onToggleAutoRefresh');
    expect(headerSource).toContain('aria-pressed={autoRefresh}');
  });

  test('provides auth file RPM and auto-refresh translations in all seven locales', () => {
    const requiredKeys = [
      'rpm_label',
      'rpm_value_limited',
      'rpm_value_observed',
      'rpm_in_flight',
      'rpm_reset_short',
      'rpm_tooltip_limited',
      'rpm_tooltip_observed',
      'auto_refresh_button',
      'auto_refresh_on_hint',
      'auto_refresh_off_hint',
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
