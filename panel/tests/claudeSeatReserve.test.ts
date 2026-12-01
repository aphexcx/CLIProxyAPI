import { afterAll, beforeAll, expect, spyOn, test } from 'bun:test';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import i18n from '@/i18n';
import { apiClient } from '@/services/api/client';
import {
  CLAUDE_SEAT_RESERVE_PATH,
  endClaudeSeatReserve,
  firstClaudeSeatReserveReset,
  liftClaudeSeatReserve,
  readClaudeSeatReserve,
  runClaudeSeatReserveAction,
  type ClaudeSeatReserve,
  type ClaudeSeatReserveRequest,
} from '@/services/api/claudeSeatReserve';
import {
  ClaudeSeatReserveView,
  type ClaudeSeatReserveViewProps,
} from '@/features/quota/providers/claude/ClaudeSeatReserve';

const fableReset = '2099-01-03T00:00:00Z';
const weekReset = '2099-01-02T00:00:00Z';

const heldAtFable: ClaudeSeatReserve = {
  windows: [
    {
      window: 'Fable',
      cap: 80,
      utilization: 85,
      resets_at: fableReset,
      state: 'held',
      all_models: false,
      models: ['claude-fable-5-2'],
    },
    {
      window: 'seven_day',
      cap: 70,
      utilization: 50,
      resets_at: weekReset,
      state: 'open',
      all_models: true,
    },
  ],
  lifted: false,
  held: ['Fable'],
};

const render = (props: Partial<ClaudeSeatReserveViewProps> & { reserve: ClaudeSeatReserve }) =>
  renderToStaticMarkup(
    createElement(ClaudeSeatReserveView, { formatTime: (iso: string) => `<${iso}>`, ...props })
  )
    .replaceAll('&lt;', '<')
    .replaceAll('&gt;', '>');

// Other test files share this i18n instance: put its language back afterwards.
let previousLanguage = '';
beforeAll(async () => {
  previousLanguage = i18n.language;
  await i18n.changeLanguage('en');
});
afterAll(async () => {
  await i18n.changeLanguage(previousLanguage);
});

test('the card shows both ceilings and which one holds the seat', () => {
  const html = render({ reserve: heldAtFable });
  expect(html).toContain('Pool ceilings');
  expect(html).toContain('Fable: ceiling 80%, used 85% · holds the seat');
  expect(html).toContain('7-day (all models): ceiling 70%, used 50% · open to the pool');
  expect(html).toContain('data-reserve-window="Fable" data-reserve-state="held"');
  expect(html).toContain('data-reserve-window="seven_day" data-reserve-state="open"');
  expect(html).toContain('data-reserve-held="true"');
  expect(html).toContain('Lift until reset');
  expect(html).not.toContain('End now');
});

test('the weekly ceiling and a stale figure each show as holding the seat', () => {
  const reserve: ClaudeSeatReserve = {
    windows: [
      { window: 'Fable', cap: 80, state: 'stale', all_models: false },
      {
        window: 'seven_day',
        cap: 70,
        utilization: 72.4,
        resets_at: weekReset,
        state: 'held',
        all_models: true,
      },
    ],
    lifted: false,
    held: ['Fable', 'seven_day'],
  };
  const html = render({ reserve });
  expect(html).toContain('Fable: ceiling 80%, no usage figure · holds the seat (no fresh figure)');
  expect(html).toContain('7-day (all models): ceiling 70%, used 72% · holds the seat');
});

test('lifting asks first and names the first reset among the ceilings', () => {
  expect(firstClaudeSeatReserveReset(heldAtFable, Date.parse('2098-12-31T00:00:00Z'))).toBe(
    weekReset
  );
  const html = render({ reserve: heldAtFable, confirming: true });
  expect(html).toContain(`Lift every ceiling of this seat until <${weekReset}>?`);
  expect(html).toContain('>Lift</button>');
  expect(html).toContain('>Cancel</button>');
  expect(html).not.toContain('Lift until reset');
  const unknown = render({
    reserve: {
      ...heldAtFable,
      windows: heldAtFable.windows.map(({ resets_at: _drop, ...window }) => window),
    },
    confirming: true,
  });
  expect(unknown).toContain('for up to a day? No reset time is known yet.');
});

test('a lifted seat says who lifted it and until when, and offers End now', () => {
  const lifted: ClaudeSeatReserve = {
    windows: heldAtFable.windows.map((window) => ({ ...window, state: 'lifted' })),
    lifted: true,
    held: [],
    override: { until: weekReset, at: '2098-12-31T00:00:00Z', by: 'quota page' },
  };
  const html = render({ reserve: lifted });
  expect(html).toContain(`Lifted until <${weekReset}> by quota page.`);
  expect(html).toContain('End now');
  expect(html).toContain('· lifted');
  expect(html).not.toContain('Lift until reset');
  expect(html).toContain('data-reserve-held="false"');
});

test('unreadable ceilings show the hold on every model and offer no lift', () => {
  const html = render({
    reserve: { windows: [], lifted: false, held: ['invalid'], error: 'bad ceilings' },
  });
  expect(html).toContain('the pool is kept off every model of the seat');
  expect(html).not.toContain('Lift until reset');
});

test('a refusal from the hub is shown on the card', () => {
  const html = render({
    reserve: heldAtFable,
    error: 'the seat changed since it was read; read it again',
  });
  expect(html).toContain('The hub refused: the seat changed since it was read; read it again');
});

test('the control sends the seat as the card read it, recorded as the quota page', async () => {
  const sent: Array<[string, ClaudeSeatReserveRequest]> = [];
  const answer = { ...heldAtFable, lifted: true, held: [] };
  const actions = {
    lift: async (request: ClaudeSeatReserveRequest) => {
      sent.push(['lift', request]);
      return { credential_generation: '3:4', quota_reserve: answer };
    },
    end: async (request: ClaudeSeatReserveRequest) => {
      sent.push(['end', request]);
      return { quota_reserve: heldAtFable };
    },
  };
  const lifted = await runClaudeSeatReserveAction(
    'lift',
    { authIndex: 'seat-index', generation: '3:3' },
    actions
  );
  expect(lifted).toEqual({ reserve: answer, generation: '3:4' });
  const ended = await runClaudeSeatReserveAction(
    'end',
    { authIndex: 'seat-index', generation: '3:4' },
    actions
  );
  expect(ended).toEqual({ reserve: heldAtFable, generation: '3:4' });
  expect(sent).toEqual([
    ['lift', { auth_index: 'seat-index', credential_generation: '3:3', by: 'quota page' }],
    ['end', { auth_index: 'seat-index', credential_generation: '3:4', by: 'quota page' }],
  ]);
});

test('the api posts and deletes the reserve-override route with the body', async () => {
  const post = spyOn(apiClient, 'post').mockResolvedValue({ status: 'ok' });
  const remove = spyOn(apiClient, 'delete').mockResolvedValue({ status: 'ok' });
  try {
    const body = { auth_index: 'seat-index', credential_generation: '1:1', by: 'quota page' };
    await liftClaudeSeatReserve(body);
    await endClaudeSeatReserve(body);
    expect(CLAUDE_SEAT_RESERVE_PATH).toBe('/claude/reserve-override');
    expect(post).toHaveBeenCalledWith('/claude/reserve-override', body);
    expect(remove).toHaveBeenCalledWith('/claude/reserve-override', { data: body });
  } finally {
    post.mockRestore();
    remove.mockRestore();
  }
});

test('a listing entry without a reserve shows nothing', () => {
  expect(readClaudeSeatReserve(undefined)).toBeUndefined();
  expect(readClaudeSeatReserve({ windows: 'x' })).toBeUndefined();
  expect(readClaudeSeatReserve(heldAtFable)).toBe(heldAtFable);
});

test('every reserve label is translated in all supported locales', async () => {
  const english = (await Bun.file('src/i18n/locales/en.json').json()) as Record<
    string,
    Record<string, string>
  >;
  const keys = Object.keys(english.claude_seat_reserve);
  expect(keys.length).toBeGreaterThan(0);
  for (const locale of ['zh-CN', 'zh-TW', 'ru', 'ko', 'vi']) {
    const json = (await Bun.file(`src/i18n/locales/${locale}.json`).json()) as Record<
      string,
      Record<string, string>
    >;
    for (const key of keys) {
      expect(typeof json.claude_seat_reserve?.[key]).toBe('string');
      expect(json.claude_seat_reserve[key].length).toBeGreaterThan(0);
    }
  }
});
