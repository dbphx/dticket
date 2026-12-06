import { describe, expect, it, vi } from 'vitest';
import { pageLife } from '../src/pagelife.js';

describe('the page poller has one owner (GO-API-137)', () => {
  it('the current render keeps its stop; the next render stops it', () => {
    const life = pageLife();
    const stop = vi.fn();
    life.claim(life.begin(), stop);
    expect(stop).not.toHaveBeenCalled();
    life.begin();
    expect(stop).toHaveBeenCalledTimes(1);
  });

  it('a render replaced while it was loading (a language switch) stops its own poller at once', () => {
    const life = pageLife();
    const first = life.begin(); // the render before the switch, still awaiting the api
    const second = life.begin(); // the switch re-renders
    const newer = vi.fn();
    life.claim(second, newer);
    const stale = vi.fn();
    life.claim(first, stale); // the first render finishes late
    expect(stale).toHaveBeenCalledTimes(1);
    expect(newer).not.toHaveBeenCalled();
    life.begin();
    expect(newer).toHaveBeenCalledTimes(1);
  });
});
