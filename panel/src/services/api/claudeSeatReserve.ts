/**
 * A Claude seat's reserve: ceilings set in the seat file that keep part of the
 * seat's quota back from the pool. The v8 credential listing reports them as
 * quota_reserve; the hub's reserve-override route is the only way to lift
 * them, for a bounded time, or to end a lift early.
 */

import { apiClient } from './client';

export const CLAUDE_SEAT_RESERVE_PATH = '/claude/reserve-override';
/** The record the quota page writes as `by` for a click on a card. */
export const CLAUDE_SEAT_RESERVE_PANEL_BY = 'quota page';

export type ClaudeSeatReserveState = 'open' | 'held' | 'stale' | 'lifted';

export interface ClaudeSeatReserveWindow {
  window: string;
  cap: number;
  utilization?: number;
  observed_at?: string;
  resets_at?: string;
  state: ClaudeSeatReserveState | string;
  /** True for an account-wide window, which holds every model of the seat. */
  all_models: boolean;
  models?: string[];
}

export interface ClaudeSeatReserveOverride {
  until: string;
  at: string;
  by: string;
  reason?: string;
  windows?: string[];
}

export interface ClaudeSeatReserve {
  windows: ClaudeSeatReserveWindow[];
  override?: ClaudeSeatReserveOverride;
  lifted: boolean;
  /** The windows holding the seat now; "invalid" when its ceilings cannot be read. */
  held: string[];
  error?: string;
}

export interface ClaudeSeatReserveRequest {
  auth_index: string;
  credential_generation: string;
  by: string;
  reason?: string;
}

export interface ClaudeSeatReserveAnswer {
  status?: string;
  auth_index?: string;
  credential_generation?: string;
  quota_reserve?: ClaudeSeatReserve;
}

/** Reads a listing entry's quota_reserve, or undefined when the seat has none. */
export function readClaudeSeatReserve(value: unknown): ClaudeSeatReserve | undefined {
  if (!value || typeof value !== 'object') return undefined;
  const record = value as Partial<ClaudeSeatReserve>;
  if (!Array.isArray(record.windows) || !Array.isArray(record.held)) return undefined;
  return record as ClaudeSeatReserve;
}

/** The first reset among the seat's ceilings: the latest end a lift of all of them may have. */
export function firstClaudeSeatReserveReset(
  reserve: ClaudeSeatReserve,
  now = Date.now()
): string | undefined {
  let first: string | undefined;
  for (const window of reserve.windows) {
    if (!window.resets_at) continue;
    const at = Date.parse(window.resets_at);
    if (!Number.isFinite(at) || at <= now) continue;
    if (first === undefined || at < Date.parse(first)) first = window.resets_at;
  }
  return first;
}

/** Lifts every ceiling of the seat until the first reset among them (the hub picks that time). */
export function liftClaudeSeatReserve(request: ClaudeSeatReserveRequest) {
  return apiClient.post<ClaudeSeatReserveAnswer>(CLAUDE_SEAT_RESERVE_PATH, request);
}

/** Ends the seat's override now, so its ceilings hold again. */
export function endClaudeSeatReserve(request: ClaudeSeatReserveRequest) {
  return apiClient.delete<ClaudeSeatReserveAnswer>(CLAUDE_SEAT_RESERVE_PATH, { data: request });
}

export interface ClaudeSeatReserveActions {
  lift: (request: ClaudeSeatReserveRequest) => Promise<ClaudeSeatReserveAnswer>;
  end: (request: ClaudeSeatReserveRequest) => Promise<ClaudeSeatReserveAnswer>;
}

export const CLAUDE_SEAT_RESERVE_ACTIONS: ClaudeSeatReserveActions = {
  lift: liftClaudeSeatReserve,
  end: endClaudeSeatReserve,
};

/** A seat's reserve as the hub last reported it, with the generation it came with. */
export interface ClaudeSeatReserveUpdate {
  name: string;
  quota_reserve?: ClaudeSeatReserve;
  credential_generation?: string;
}

const reserveListeners = new Set<(updates: ClaudeSeatReserveUpdate[]) => void>();
let reserveAnswers = 0;

/** The quota page keeps its list current from these, so a remounted card shows the hub's state. */
export function subscribeClaudeSeatReserves(
  listener: (updates: ClaudeSeatReserveUpdate[]) => void
) {
  reserveListeners.add(listener);
  return () => {
    reserveListeners.delete(listener);
  };
}

export function publishClaudeSeatReserves(updates: ClaudeSeatReserveUpdate[]) {
  for (const listener of reserveListeners) listener(updates);
}

/** Counts Lift and End answers: a listing read begun before one is older than it. */
export const captureClaudeSeatReserveAnswers = () => reserveAnswers;

/**
 * The list with each named seat's reserve replaced; the same list when none
 * changed. An update from another generation of the seat is skipped: a
 * generation change already reloads the whole list, identity included.
 */
export function applyClaudeSeatReserveUpdates<
  T extends { name: string; quota_reserve?: ClaudeSeatReserve; credential_generation?: string },
>(files: T[], updates: ClaudeSeatReserveUpdate[]): T[] {
  const byName = new Map(updates.map((update) => [update.name, update]));
  let changed = false;
  const next = files.map((file) => {
    const update = byName.get(file.name);
    if (
      !update ||
      update.credential_generation !== file.credential_generation ||
      JSON.stringify(update.quota_reserve) === JSON.stringify(file.quota_reserve)
    ) {
      return file;
    }
    changed = true;
    return { ...file, quota_reserve: update.quota_reserve };
  });
  return changed ? next : files;
}

/**
 * One press of the card's control: the seat as the card read it (its name,
 * index and generation), recorded as the quota page. Answers the hub's new
 * reserve, or undefined when the answer carries none; the quota page's list
 * takes the same answer.
 */
export async function runClaudeSeatReserveAction(
  action: 'lift' | 'end',
  seat: { name: string; authIndex: string; generation: string },
  actions: ClaudeSeatReserveActions = CLAUDE_SEAT_RESERVE_ACTIONS
): Promise<{ reserve: ClaudeSeatReserve; generation: string } | undefined> {
  const request: ClaudeSeatReserveRequest = {
    auth_index: seat.authIndex,
    credential_generation: seat.generation,
    by: CLAUDE_SEAT_RESERVE_PANEL_BY,
  };
  const result = await actions[action](request);
  reserveAnswers++;
  const reserve = readClaudeSeatReserve(result?.quota_reserve);
  if (!reserve) return undefined;
  const generation = result?.credential_generation ?? seat.generation;
  publishClaudeSeatReserves([
    { name: seat.name, quota_reserve: reserve, credential_generation: generation },
  ]);
  return { reserve, generation };
}
