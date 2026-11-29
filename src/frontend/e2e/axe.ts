import type { Page } from '@playwright/test';

// Same rule set as .claude/skills/live-results-experiment-accessibility/scripts/axe-scan.mjs
export const TAGS = ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice'];

// Badges ease between colours for over a second, and a replay that is still arriving starts new transitions; axe must
// not measure a colour half way between two. Wait until no finite animation has run for a few frames.
export async function settleTransitions(page: Page) {
  await page.evaluate(async () => {
    // a finished animation that holds its last frame stays listed, so only running ones are waited for
    const finite = () => document.getAnimations().filter((a) => a.playState === 'running' && a.effect?.getComputedTiming().iterations !== Infinity);
    for (let quiet = 0; quiet < 5; ) {
      const running = finite();
      if (running.length) {
        quiet = 0;
        await Promise.all(running.map((a) => a.finished.catch(() => undefined)));
      } else quiet++;
      await new Promise((resolve) => requestAnimationFrame(() => resolve(undefined)));
    }
  });
}
