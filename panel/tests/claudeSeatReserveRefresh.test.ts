import { afterAll, afterEach, beforeAll, expect, spyOn, test } from 'bun:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import i18n from '@/i18n';
import { apiClient } from '@/services/api/client';
import {
  applyClaudeSeatReserveUpdates,
  runClaudeSeatReserveAction,
  subscribeClaudeSeatReserves,
  type ClaudeSeatReserve,
  type ClaudeSeatReserveActions,
  type ClaudeSeatReserveUpdate,
} from '@/services/api/claudeSeatReserve';
import { ClaudeSeatReserveSection } from '@/features/quota/providers/claude/ClaudeSeatReserve';
import {
  QUOTA_CACHE_READ_INTERVAL_MS,
  subscribeQuotaCacheReads,
} from '@/features/quota/cachedQuotaReads';
import { useQuotaStore } from '@/stores/useQuotaStore';
import type { AuthFileItem } from '@/types';

const reset = '2099-01-03T00:00:00Z';
const held: ClaudeSeatReserve = {
  windows: [
    {
      window: 'Fable',
      cap: 80,
      utilization: 85,
      resets_at: reset,
      state: 'held',
      all_models: false,
    },
  ],
  lifted: false,
  held: ['Fable'],
};
const lifted: ClaudeSeatReserve = {
  windows: [{ ...held.windows[0], state: 'lifted' }],
  lifted: true,
  held: [],
  override: { until: reset, at: '2098-12-31T00:00:00Z', by: 'quota page' },
};
const seat: AuthFileItem = {
  name: 'claude-seat.json',
  type: 'claude',
  authIndex: 'seat-index',
  credential_generation: '3:3',
  quota_reserve: held,
};
const other: AuthFileItem = {
  name: 'codex.json',
  type: 'codex',
  authIndex: 'other-index',
  credential_generation: '1:1',
};

const cleanups: (() => void)[] = [];
afterEach(() => {
  cleanups
    .splice(0)
    .reverse()
    .forEach((cleanup) => cleanup());
  useQuotaStore.getState().clearQuotaCache();
});

// Other test files share this i18n instance: put its language back afterwards.
let previousLanguage = '';
beforeAll(async () => {
  previousLanguage = i18n.language;
  await i18n.changeLanguage('en');
});
afterAll(async () => {
  await i18n.changeLanguage(previousLanguage);
});

/** Collects what the quota page would receive from the reserve channel. */
const watchUpdates = () => {
  const updates: ClaudeSeatReserveUpdate[][] = [];
  cleanups.push(subscribeClaudeSeatReserves((next) => updates.push(next)));
  return updates;
};

/** The page's list after it takes every update received so far. */
const pageList = (files: AuthFileItem[], updates: ClaudeSeatReserveUpdate[][]) =>
  updates.splice(0).reduce((current, next) => applyClaudeSeatReserveUpdates(current, next), files);

/** Runs the shared 5-second read by hand. */
const sharedReadTimer = () => {
  const timers = new Map<number, () => Promise<void>>();
  let timerID = 0;
  const timeout = spyOn(globalThis, 'setTimeout').mockImplementation(((
    fn: () => Promise<void>,
    delay: number
  ) => {
    expect(delay).toBe(QUOTA_CACHE_READ_INTERVAL_MS);
    timers.set(++timerID, fn);
    return timerID;
  }) as typeof setTimeout);
  const clear = spyOn(globalThis, 'clearTimeout').mockImplementation(((id: number) => {
    timers.delete(id);
  }) as typeof clearTimeout);
  cleanups.push(() => {
    timeout.mockRestore();
    clear.mockRestore();
  });
  return async () => {
    expect(timers.size).toBe(1);
    const [id, callback] = [...timers.entries()][0];
    timers.delete(id);
    await callback();
  };
};

// The hub keeps the seat's generation across a Lift and an End: the override is
// not a credential change.
const answering = (sent: string[]): ClaudeSeatReserveActions => ({
  lift: async (request) => {
    sent.push(`lift ${request.credential_generation}`);
    return { credential_generation: '3:3', quota_reserve: lifted };
  },
  end: async (request) => {
    sent.push(`end ${request.credential_generation}`);
    return { credential_generation: '3:3', quota_reserve: held };
  },
});

// A tab switch, a search or a page change mounts the card again from the page's list.
const remount = (file: AuthFileItem) =>
  renderToStaticMarkup(createElement(ClaudeSeatReserveSection, { file }));

test('after a Lift a remounted card reads Lifted; after an End it offers no End to refuse', async () => {
  const updates = watchUpdates();
  const sent: string[] = [];
  const actions = answering(sent);
  let files = [seat, other];
  await runClaudeSeatReserveAction(
    'lift',
    { name: seat.name, authIndex: 'seat-index', generation: '3:3' },
    actions
  );
  files = pageList(files, updates);
  expect(files[0]).toEqual({ ...seat, quota_reserve: lifted });
  expect(files[1]).toBe(other);
  const afterLift = remount(files[0]);
  expect(afterLift).toContain('data-reserve-state="lifted"');
  expect(afterLift).toContain('Lifted until');
  expect(afterLift).toContain('End now');
  expect(afterLift).not.toContain('Lift until reset');

  await runClaudeSeatReserveAction(
    'end',
    { name: seat.name, authIndex: 'seat-index', generation: files[0].credential_generation ?? '' },
    actions
  );
  files = pageList(files, updates);
  expect(sent).toEqual(['lift 3:3', 'end 3:3']);
  expect(files[0]).toEqual({ ...seat, quota_reserve: held });
  // The old listing said Lifted; an End pressed on it gets the hub's 409.
  const afterEnd = remount(files[0]);
  expect(afterEnd).toContain('data-reserve-state="held"');
  expect(afterEnd).toContain('Lift until reset');
  expect(afterEnd).not.toContain('End now');
});

test('the page list keeps unchanged entries, skips another generation, and drops a gone reserve', () => {
  const files = [seat, other];
  expect(
    applyClaudeSeatReserveUpdates(files, [
      { name: seat.name, quota_reserve: held, credential_generation: '3:3' },
      { name: other.name, credential_generation: '1:1' },
      { name: 'gone.json', quota_reserve: lifted, credential_generation: '9:9' },
    ])
  ).toBe(files);
  // A new generation reloads the whole list (the card's identity too), not just its reserve.
  expect(
    applyClaudeSeatReserveUpdates(files, [
      { name: seat.name, quota_reserve: lifted, credential_generation: '3:9' },
    ])
  ).toBe(files);
  const cleared = applyClaudeSeatReserveUpdates(files, [
    { name: seat.name, credential_generation: '3:3' },
  ]);
  expect(cleared[0]).toEqual({ ...seat, quota_reserve: undefined });
  expect(cleared[1]).toBe(other);
});

test('each shared 5-second read updates every seat reserve on the page', async () => {
  const tick = sharedReadTimer();
  const updates = watchUpdates();
  const opened: ClaudeSeatReserve = {
    windows: [{ ...held.windows[0], utilization: 0, state: 'open' }],
    lifted: false,
    held: [],
  };
  const get = spyOn(apiClient, 'get').mockResolvedValue({
    files: [{ ...seat, quota_reserve: opened }, other],
  });
  cleanups.push(() => get.mockRestore());
  cleanups.push(subscribeQuotaCacheReads());
  await tick();
  expect(get).toHaveBeenCalledTimes(1);
  const files = pageList([seat, other], updates);
  expect(files[0]).toEqual({ ...seat, quota_reserve: opened });
  expect(files[1]).toBe(other);
  expect(remount(files[0])).toContain('data-reserve-held="false"');
});

test('a shared read that began before a Lift answered does not put the old reserve back', async () => {
  const tick = sharedReadTimer();
  const updates = watchUpdates();
  let finish!: () => void;
  const get = spyOn(apiClient, 'get').mockImplementation((async () => {
    await new Promise<void>((resolve) => {
      finish = resolve;
    });
    return { files: [seat, other] };
  }) as typeof apiClient.get);
  cleanups.push(() => get.mockRestore());
  cleanups.push(subscribeQuotaCacheReads());
  const reading = tick();
  await runClaudeSeatReserveAction(
    'lift',
    { name: seat.name, authIndex: 'seat-index', generation: '3:3' },
    answering([])
  );
  finish();
  await reading;
  expect(get).toHaveBeenCalledTimes(1);
  const files = pageList([seat, other], updates);
  expect(files[0]).toEqual({ ...seat, quota_reserve: lifted });
});
