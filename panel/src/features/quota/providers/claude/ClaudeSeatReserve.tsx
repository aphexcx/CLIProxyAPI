import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import type { TFunction } from 'i18next';
import type { AuthFileItem } from '@/types/authFile';
import {
  CLAUDE_SEAT_RESERVE_ACTIONS,
  firstClaudeSeatReserveReset,
  readClaudeSeatReserve,
  runClaudeSeatReserveAction,
  type ClaudeSeatReserve,
  type ClaudeSeatReserveActions,
  type ClaudeSeatReserveWindow,
} from '@/services/api/claudeSeatReserve';

export interface ClaudeSeatReserveViewProps {
  reserve: ClaudeSeatReserve;
  confirming?: boolean;
  busy?: boolean;
  error?: string;
  formatTime: (iso: string) => string;
  actionClassName?: string;
  onLift?: () => void;
  onConfirm?: () => void;
  onCancel?: () => void;
  onEnd?: () => void;
}

function windowName(t: TFunction, window: ClaudeSeatReserveWindow): string {
  if (window.window === 'seven_day') return t('claude_seat_reserve.window_seven_day');
  if (window.window === 'five_hour') return t('claude_seat_reserve.window_five_hour');
  return t('claude_seat_reserve.window_model', { window: window.window });
}

function windowLine(t: TFunction, window: ClaudeSeatReserveWindow): string {
  const name = windowName(t, window);
  const figure =
    typeof window.utilization === 'number'
      ? t('claude_seat_reserve.line', {
          window: name,
          cap: window.cap,
          used: Math.round(window.utilization),
        })
      : t('claude_seat_reserve.line_no_figure', { window: name, cap: window.cap });
  const known = ['open', 'held', 'stale', 'lifted'];
  const state = known.includes(window.state) ? window.state : 'held';
  return `${figure} · ${t(`claude_seat_reserve.state_${state}`)}`;
}

/** The card's reserve: each ceiling, which of them holds the seat, and the override control. */
export function ClaudeSeatReserveView({
  reserve,
  confirming = false,
  busy = false,
  error,
  formatTime,
  actionClassName,
  onLift,
  onConfirm,
  onCancel,
  onEnd,
}: ClaudeSeatReserveViewProps) {
  const { t } = useTranslation();
  const until = firstClaudeSeatReserveReset(reserve);
  const lifted = reserve.lifted && reserve.override;
  const canLift = !lifted && !reserve.error && reserve.windows.length > 0;
  return (
    <div
      aria-label={t('claude_seat_reserve.title')}
      data-reserve-held={reserve.held.length > 0 ? 'true' : 'false'}
    >
      <strong>{t('claude_seat_reserve.title')}</strong>
      {reserve.error ? (
        <div role="alert">{t('claude_seat_reserve.invalid')}</div>
      ) : (
        reserve.windows.map((window) => (
          <div
            key={window.window}
            data-reserve-window={window.window}
            data-reserve-state={window.state}
          >
            {windowLine(t, window)}
          </div>
        ))
      )}
      {lifted && reserve.override && (
        <div data-reserve-override="active">
          {t('claude_seat_reserve.lifted', {
            until: formatTime(reserve.override.until),
            by: reserve.override.by,
          })}{' '}
          <button type="button" className={actionClassName} disabled={busy} onClick={onEnd}>
            {t('claude_seat_reserve.end')}
          </button>
        </div>
      )}
      {canLift && !confirming && (
        <div>
          <button type="button" className={actionClassName} disabled={busy} onClick={onLift}>
            {t('claude_seat_reserve.lift')}
          </button>
        </div>
      )}
      {canLift && confirming && (
        <div role="group" data-reserve-confirm="true">
          <div>
            {until
              ? t('claude_seat_reserve.lift_confirm', { until: formatTime(until) })
              : t('claude_seat_reserve.lift_confirm_unknown')}
          </div>
          <button type="button" className={actionClassName} disabled={busy} onClick={onConfirm}>
            {t('claude_seat_reserve.confirm')}
          </button>{' '}
          <button type="button" className={actionClassName} disabled={busy} onClick={onCancel}>
            {t('claude_seat_reserve.cancel')}
          </button>
        </div>
      )}
      {busy && <div aria-live="polite">{t('claude_seat_reserve.busy')}</div>}
      {error && <div role="alert">{t('claude_seat_reserve.failed', { error })}</div>}
    </div>
  );
}

/** The card's reserve section: shown only for a Claude seat that carries ceilings. */
export function ClaudeSeatReserveSection({
  file,
  actionClassName,
  actions = CLAUDE_SEAT_RESERVE_ACTIONS,
}: {
  file: AuthFileItem;
  actionClassName?: string;
  actions?: ClaudeSeatReserveActions;
}) {
  const { i18n } = useTranslation();
  const listed = readClaudeSeatReserve(file.quota_reserve);
  const basis = JSON.stringify([file.credential_generation ?? '', listed ?? null]);
  // The route's own answer stands until the page reads the seat again.
  const [answer, setAnswer] = useState<{
    basis: string;
    reserve: ClaudeSeatReserve;
    generation: string;
  }>();
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const current = answer && answer.basis === basis ? answer : undefined;
  const reserve = current?.reserve ?? listed;
  const generation = current?.generation ?? file.credential_generation ?? '';
  const authIndex = file.authIndex == null ? '' : String(file.authIndex);
  if (!reserve) return null;
  const formatTime = (iso: string) => {
    const at = new Date(iso);
    return Number.isNaN(at.getTime()) ? iso : at.toLocaleString(i18n.resolvedLanguage);
  };
  const send = async (action: 'lift' | 'end') => {
    if (!authIndex || !generation || busy) return;
    setBusy(true);
    setError(undefined);
    try {
      const next = await runClaudeSeatReserveAction(
        action,
        { name: file.name, authIndex, generation },
        actions
      );
      if (next) setAnswer({ basis, ...next });
      setConfirming(false);
    } catch (errSend) {
      setError(errSend instanceof Error ? errSend.message : String(errSend));
    } finally {
      setBusy(false);
    }
  };
  return (
    <ClaudeSeatReserveView
      reserve={reserve}
      confirming={confirming}
      busy={busy}
      error={error}
      formatTime={formatTime}
      actionClassName={actionClassName}
      onLift={() => setConfirming(true)}
      onCancel={() => setConfirming(false)}
      onConfirm={() => void send('lift')}
      onEnd={() => void send('end')}
    />
  );
}
