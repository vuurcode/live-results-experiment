import AxeBuilder from '@axe-core/playwright';
import { type APIRequestContext, expect, test } from '@playwright/test';
import { settleTransitions, TAGS } from './axe';
import { MARATHON_KEY } from './env';

/** Pushes messages the way the forwarder does, and returns the id of the competition they belong to. */
async function push(request: APIRequestContext, messages: string[], end = false): Promise<string> {
  const res = await request.post('/api/marathon-live-results', {
    headers: { Authorization: `Bearer ${MARATHON_KEY}` },
    data: { sender: 'e2e00000000000000000000000000001', session: 'e2e', messages, end },
  });
  expect(res.ok()).toBeTruthy();
  return (await res.json()).competitionId;
}

const race = [
  '{WI,1001,Mass Start Final,Mass Start,E2E Marathon Cup,Testville,Women}',
  '{WL,16,400}',
  '{D,1,11,,Competitor 1,}',
  '{D,2,12,,Competitor 2,}',
];

test.describe('marathon', () => {
  // leaves the marathon ended, so that it is not live for the tests that follow
  test.afterAll(async ({ request }) => {
    await push(request, [], true);
  });

  test('a marathon race is listed as a competition and shown as a mass start that follows the marathon', async ({ page, request }) => {
    const id = await push(request, [...race, '{S,1,1,1,400,31000,31000,False,1,0}', '{S,2,1,1,400,31500,31500,False,1,0}']);
    await page.goto(`/?competitionId=${id}`);
    await expect(page.locator('#competitionSelect option:checked')).toContainText('Testville · E2E Marathon Cup · Marathon');
    const cards = page.locator('app-mass-start-race-row .mass-card');
    await expect(cards).toHaveCount(2);
    await expect(cards.first()).toContainText('Competitor 1');
    await expect(cards.first()).toContainText('31.');

    await push(request, ['{S,2,2,2,800,61000,29500,False,1,0}']);
    await expect(cards.first()).toContainText('Competitor 2');
    await expect(cards.first().locator('.lap-time-badge:not(.lap-time-placeholder)')).toHaveCount(2);

    await settleTransitions(page);
    const { violations } = await new AxeBuilder({ page }).withTags(TAGS).analyze();
    expect(violations.map((v) => `${v.id}: ${v.nodes[0]?.target.join(' ')} ${v.nodes[0]?.any[0]?.message ?? ''}`)).toEqual([]);
  });

  test('a lap that was not seen shows a dash', async ({ page, request }) => {
    const id = await push(request, [
      ...race.map((m) => m.replace('1001', '1002')),
      '{S,1,3,3,1200,92000,30000,False,1,0}',
    ]);
    await page.goto(`/?competitionId=${id}`);
    const card = page.locator('app-mass-start-race-row .mass-card', { hasText: 'Competitor 1' }).first();
    const laps = card.locator('.lap-time-badge:not(.lap-time-placeholder)');
    await expect(laps).toHaveCount(3);
    await expect(card.locator('.mass-rank-badge')).toHaveCount(1);
    // newest first
    await expect(laps.first()).toContainText('30');
    // a dash to look at, words for a screen reader, and no colour that says something about the pace
    for (const unseen of [laps.nth(1), laps.nth(2)]) {
      await expect(unseen.locator('[aria-hidden="true"]')).toHaveText('–');
      await expect(unseen.locator('.visually-hidden')).toHaveText('no time');
      await expect(unseen).toHaveClass(/lap-badge-unknown/);
    }
    await expect(card).toHaveAccessibleName(/no time/);
    // a standing that came without times cannot be ranked
    await push(request, ['{S,2,3,3,1200,0,0,False,1,0}']);
    const untimed = page.locator('app-mass-start-race-row .mass-card', { hasText: 'Competitor 2' }).first();
    await expect(untimed.locator('.lap-time-badge:not(.lap-time-placeholder)')).toHaveCount(3);
    await expect(untimed.locator('.mass-rank-badge')).toHaveCount(0);

    await page.setViewportSize({ width: 320, height: 700 });
    for (const colorScheme of ['light', 'dark'] as const) {
      await page.emulateMedia({ colorScheme });
      await expect(page.locator('html')).toHaveAttribute('data-coreui-theme', colorScheme);
      await settleTransitions(page);
      const { violations } = await new AxeBuilder({ page }).withTags(TAGS).analyze();
      expect(violations.map((v) => `${colorScheme} ${v.id}`)).toEqual([]);
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(320);
    }
  });
});
