import { useTranslation } from 'react-i18next';
import { rpmTone } from '@/services/api/poolScheduling';
import styles from './PoolSchedulingPage.module.scss';

export function RpmBadge({
  used = 0,
  limit = 0,
  resetSeconds = 0,
  inFlight = 0,
  disabled = false,
  unavailable = false,
  cooldownSeconds = 0,
  compact = false,
}: {
  used?: number;
  limit?: number;
  resetSeconds?: number;
  inFlight?: number;
  disabled?: boolean;
  unavailable?: boolean;
  cooldownSeconds?: number;
  compact?: boolean;
}) {
  const { t } = useTranslation();
  const tone = rpmTone(used, limit);
  const percent = limit > 0 ? Math.min(100, Math.round((used / limit) * 100)) : 0;
  const label =
    limit > 0
      ? t('pool_scheduling.rpm_usage', { used, limit })
      : t('pool_scheduling.rpm_observed', { used });
  const toneClass =
    tone === 'full'
      ? styles.rpmFull
      : tone === 'warn'
        ? styles.rpmWarn
        : tone === 'ok'
          ? styles.rpmOk
          : styles.rpmIdle;

  return (
    <div className={`${styles.rpmCluster} ${compact ? styles.rpmCompact : ''}`}>
      <span className={`${styles.rpmPill} ${toneClass}`}>
        <span className={styles.rpmText}>{label}</span>
        {limit > 0 && (
          <span className={styles.rpmTrack} aria-hidden="true">
            <span className={styles.rpmFill} style={{ width: `${percent}%` }} />
          </span>
        )}
        {limit > 0 && used >= limit && resetSeconds > 0 && (
          <span className={styles.rpmReset}>
            {t('pool_scheduling.rpm_reset_in', { seconds: resetSeconds })}
          </span>
        )}
      </span>
      {inFlight > 0 && (
        <span className={styles.inFlightPill}>
          {t('pool_scheduling.in_flight')} {inFlight}
        </span>
      )}
      {disabled ? (
        <span className={styles.statusMuted}>{t('account_pools.disabled_badge')}</span>
      ) : cooldownSeconds > 0 ? (
        <span className={styles.statusWarn}>
          {t('pool_scheduling.cooldown_in', { seconds: cooldownSeconds })}
        </span>
      ) : unavailable ? (
        <span className={styles.statusWarn}>{t('pool_scheduling.reason_unavailable')}</span>
      ) : null}
    </div>
  );
}
