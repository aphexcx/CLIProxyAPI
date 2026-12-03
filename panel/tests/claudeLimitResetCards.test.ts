import { afterAll, afterEach, beforeAll, expect, jest, spyOn, test } from 'bun:test';
import { GlobalRegistrator } from '@happy-dom/global-registrator';
import { act, createElement } from 'react';
import type { Root } from 'react-dom/client';
import { apiClient } from '@/services/api/client';
import {
  invalidateClaudeLimitResets,
  type ClaudeLimitResetSeat,
} from '@/services/api/claudeLimitResets';
import { ClaudeLimitResets } from '@/features/quota/providers/claude/ClaudeLimitResets';
import i18n from '@/i18n';

// React DOM reads the document when it loads, so it loads after the DOM. The
// DOM and the language go back as they were for the files that run after.
let createRoot: (container: Element) => Root;
let language = '';
beforeAll(async () => {
  GlobalRegistrator.register();
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  ({ createRoot } = await import('react-dom/client'));
  language = i18n.language;
  await i18n.changeLanguage('en');
});
afterAll(async () => {
  await i18n.changeLanguage(language);
  delete (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT;
  await GlobalRegistrator.unregister();
});

let mocks: { mockRestore(): void }[] = [];
let mounted: { root: Root; container: Element } | undefined;
afterEach(async () => {
  if (mounted) {
    const { root, container } = mounted;
    await act(async () => root.unmount());
    container.remove();
    mounted = undefined;
  }
  jest.useRealTimers();
  for (const mock of mocks) mock.mockRestore();
  mocks = [];
  invalidateClaudeLimitResets();
});

// Lets the cards' reads, which resolve through several promise steps, land
// inside the act that started them.
async function settle() {
  for (let step = 0; step < 10; step++) await Promise.resolve();
}

// A made-up seat's row of the hub's answer, ranked or not.
function row(name: string, rank: number | null, provisional = false): ClaudeLimitResetSeat {
  return {
    name,
    auth_index: name,
    credential_generation: '1:1',
    last_good_at: new Date(Date.now()).toISOString(),
    stale: false,
    age_seconds: 0,
    best_click_rank: rank,
    rank_reason: rank === null ? 'no usable unexpired grant' : 'holder action only',
    provisional,
    cedar_ember: {
      eligible: true,
      ineligible_reason: null,
      at_limit: true,
      weekly_resets_at: '2027-03-01T00:00:00Z',
      cooldown_until: null,
      grants: [
        {
          id: 'launch',
          label: 'Launch',
          resets_left: provisional ? 0 : 1,
          ends_at: '2027-03-08T00:00:00Z',
          type: 'weekly',
          clears: ['seven_day_overage_included'],
          usable_now: !provisional,
        },
      ],
    },
  };
}

test('every mounted card reads again on the short cadence while any seat is provisional', async () => {
  jest.useFakeTimers();
  const answers = [
    // The claim's first answer: alpha provisional and unranked, bravo first.
    { seats: [row('alpha.json', null, true), row('bravo.json', 1)], ranking_rule: 'fixture' },
    // alpha's own fresh read: alpha first, bravo second.
    { seats: [row('alpha.json', 1), row('bravo.json', 2)], ranking_rule: 'fixture' },
  ];
  let served = 0;
  mocks.push(
    spyOn(apiClient, 'getConnectionRevision').mockReturnValue(100_100),
    spyOn(apiClient, 'get').mockImplementation(async () => answers[Math.min(served++, answers.length - 1)])
  );
  const container = document.createElement('div');
  document.body.appendChild(container);
  const root = createRoot(container);
  mounted = { root, container };
  await act(async () => {
    root.render(
      ['alpha.json', 'bravo.json'].map((name) =>
        createElement('section', { key: name, id: name }, createElement(ClaudeLimitResets, { name, generation: '1:1' }))
      )
    );
    await settle();
  });
  const bestClickOne = () =>
    [...container.querySelectorAll('section')]
      .filter((card) => card.textContent?.includes('Best click #1'))
      .map((card) => card.id);
  expect(served).toBe(1);
  expect(bestClickOne()).toEqual(['bravo.json']);

  await act(async () => {
    jest.advanceTimersByTime(15_000);
    await settle();
  });
  expect(served).toBe(2);
  expect(bestClickOne()).toEqual(['alpha.json']);
  expect(container.textContent).toContain('Best click #2');
});
