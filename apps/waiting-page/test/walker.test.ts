import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';
import { EN, VI } from '../src/i18n.js';
import type { ViewKind } from '../src/view.js';
import { BUBBLE_FLIP, NEAR_POSITION, NEAR_PROGRESS, pauseWhenHidden, walkPercent, walkState, walker, walkerSvg } from '../src/walker.js';

const vm = (kind: ViewKind, progress: number | null, position: number | null = null) => ({ kind, progress, position });

describe('walkPercent: where Bé Tích stands on the bar', () => {
  it('is the bar value in whole percent', () => {
    expect(walkPercent(0)).toBe(0);
    expect(walkPercent(0.424)).toBe(42);
    expect(walkPercent(0.425)).toBe(43);
    expect(walkPercent(1)).toBe(100);
  });
  it('clamps to 0–100', () => {
    expect(walkPercent(-0.3)).toBe(0);
    expect(walkPercent(1.7)).toBe(100);
  });
  it('missing or broken numbers give 0, never NaN', () => {
    for (const p of [null, undefined, Number.NaN, Infinity, -Infinity, '0.5' as unknown as number]) {
      expect(walkPercent(p)).toBe(0);
    }
  });
});

describe('walkState: far / near / admitted / paused', () => {
  it('far while the turn is a long way off', () => {
    expect(walkState(vm('WAITING', 0.2, 800))).toBe('far');
    expect(walkState(vm('WAITING', 0.89, 500))).toBe('far');
  });
  it('near in the last 10 % of the bar, or with few people ahead', () => {
    expect(walkState(vm('WAITING', NEAR_PROGRESS, 100))).toBe('near');
    expect(walkState(vm('WAITING', 0.97, 3))).toBe('near');
    expect(walkState(vm('WAITING', 0.05, NEAR_POSITION))).toBe('near');
    expect(walkState(vm('WAITING', 0.05, NEAR_POSITION + 1))).toBe('far');
  });
  it('admitted when called or admitted', () => {
    expect(walkState(vm('CALLED', 1))).toBe('admitted');
    expect(walkState(vm('ADMITTED', 1))).toBe('admitted');
    // GO-API-142: called but held for a place in the checkout: almost there, no celebration yet
    expect(walkState({ ...vm('CALLED', 1), held: true })).toBe('near');
  });
  it('paused for a pause (the organiser\'s or the technical hard pause, both kind PAUSED)', () => {
    expect(walkState(vm('PAUSED', 0.95, 2))).toBe('paused');
  });
  it('none without a bar, or on other screens', () => {
    expect(walkState(vm('WAITING', null))).toBeNull();
    expect(walkState(vm('JOIN', 0.5))).toBeNull();
    expect(walkState(vm('RECOVERING', 0.5))).toBeNull();
  });
  it('broken numbers never throw and fall back to far', () => {
    expect(walkState(vm('WAITING', Number.NaN, Number.NaN))).toBe('far');
  });
});

describe('walkerSvg: mascot.ts art, decorative', () => {
  it('splits the legs and groups the sprout for every state (fails when mascot.ts drawing drifts)', () => {
    for (const w of ['far', 'near', 'admitted', 'paused'] as const) {
      const svg = walkerSvg(w);
      expect(svg).toContain('aria-hidden="true"');
      expect(svg).toContain('m-leg-l');
      expect(svg).toContain('m-leg-r');
      expect(svg).toContain('class="m-sprout"');
    }
  });
  it('poses: wait (blinking eyes) walking, party with confetti when admitted, sleepy with a cap and zzz when paused', () => {
    expect(walkerSvg('far')).toContain('data-pose="wait"');
    expect(walkerSvg('far')).toContain('m-eyes');
    expect(walkerSvg('admitted')).toContain('m-confetti');
    const paused = walkerSvg('paused');
    expect(paused).toContain('data-pose="sleepy"');
    expect(paused).toContain('m-cap');
    expect(paused).toContain('m-zz');
    expect(walkerSvg('far')).not.toContain('m-cap');
  });
  it('the paused cap sits inside the figure, before its closing tags', () => {
    expect(walkerSvg('paused')).toMatch(/<g class="m-cap">.*<\/g><\/g><\/svg>$/);
  });
  it('never throws when mascot.ts draws differently: falls back to the plain mascot', () => {
    const other = (pose: string) => `<svg class="mascot" data-pose="${pose}" aria-hidden="true"><g class="m-fig"><path d="M0 0"/></g></svg>`;
    for (const w of ['far', 'near', 'admitted', 'paused'] as const) {
      expect(() => walkerSvg(w, other)).not.toThrow();
      expect(walkerSvg(w, other)).toBe(other(w === 'admitted' ? 'party' : w === 'paused' ? 'sleepy' : 'wait'));
    }
  });
});

describe('walker element', () => {
  it('is hidden from assistive tech, positioned by --walk-p, redraws only on a state change', () => {
    const w = walker(document, VI.almostTurn);
    expect(w.root.getAttribute('aria-hidden')).toBe('true');
    expect(w.root.hidden).toBe(true);
    w.set('far', 30);
    expect(w.root.hidden).toBe(false);
    expect(w.root.style.getPropertyValue('--walk-p')).toBe('30');
    const fig = w.root.querySelector<HTMLElement>('.walker')!;
    expect(fig.dataset.walk).toBe('far');
    expect(fig.dataset.side).toBe('right');
    w.set('far', BUBBLE_FLIP + 1);
    expect(fig.dataset.side).toBe('left');
    w.set('far', BUBBLE_FLIP);
    expect(fig.dataset.side).toBe('right');
    w.set('far', 30);
    const svg = fig.querySelector('svg');
    w.set('far', 40);
    expect(fig.querySelector('svg')).toBe(svg); // the walk cycle is not restarted
    w.set('near', 95);
    expect(fig.dataset.walk).toBe('near');
    expect(fig.dataset.side).toBe('left');
    expect(w.root.querySelector('.walker-bubble')!.textContent).toBe('Sắp tới lượt!');
    w.set('near', Number.NaN);
    expect(w.root.style.getPropertyValue('--walk-p')).toBe('0');
    w.set(null, 0);
    expect(w.root.hidden).toBe(true);
  });
  it('the bubble speaks the page language', () => {
    expect(walker(document, EN.almostTurn).root.textContent).toBe('Almost your turn!');
  });
  it('pauses animations while the tab is hidden', () => {
    let hidden = true;
    Object.defineProperty(document, 'hidden', { configurable: true, get: () => hidden });
    const sync = pauseWhenHidden(document);
    expect(document.documentElement.classList.contains('doc-hidden')).toBe(true);
    hidden = false;
    document.dispatchEvent(new Event('visibilitychange'));
    expect(document.documentElement.classList.contains('doc-hidden')).toBe(false);
    sync();
  });
});

describe('walker styles', () => {
  const css = readFileSync(resolve(process.cwd(), 'src/style.css'), 'utf8');
  const own = css.slice(css.indexOf('GO-API-138'));
  it('animates with transforms / opacity only (no layout properties in its keyframes)', () => {
    const frames = [...own.matchAll(/@keyframes w-[a-z]+ \{([^@]*?\}) \}/g)].map((m) => m[1] ?? "");
    expect(frames.length).toBeGreaterThanOrEqual(3);
    for (const f of frames) {
      for (const prop of f.matchAll(/([a-z-]+):/g)) expect(['transform', 'opacity']).toContain(prop[1]);
    }
    expect(own).toMatch(/@supports \(width: 1cqw\) \{\s*\.walker-pos \{[^}]*transform: translateX\(calc\(var\(--walk-p, 0\) \* 1cqw\)\);[^}]*transition: transform /);
  });
  it('without container units the walker still follows the bar (left: --walk-p %)', () => {
    expect(own).toMatch(/\.walker-pos \{ position: relative; left: calc\(var\(--walk-p, 0\) \* 1%\); width: 0;/);
  });
  it('reduced motion: no confetti (the global rule stops every animation and transition)', () => {
    expect(css).toMatch(/prefers-reduced-motion: reduce\) \{\s*\*, \*::before, \*::after \{ transition: none !important; animation: none !important;/);
    expect(own).toMatch(/prefers-reduced-motion: reduce\) \{[^@]*\.walker \.m-confetti \{ display: none; \}/);
  });
  it('a hidden tab pauses the walker', () => {
    expect(own).toContain('.doc-hidden .walker *');
    expect(own).toContain('animation-play-state: paused');
  });
});
