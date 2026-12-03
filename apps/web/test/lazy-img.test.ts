import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { lazyImg, resetLazyImg } from '../src/lazy-img.js';

type Cb = (entries: Array<{ isIntersecting: boolean; target: Element }>) => void;
let cb: Cb; let observed: Element[]; let unobserved: Element[]; let options: { rootMargin?: string } | undefined;

beforeEach(() => {
  observed = []; unobserved = []; resetLazyImg();
  vi.stubGlobal('IntersectionObserver', class {
    constructor(c: Cb, o?: { rootMargin?: string }) { cb = c; options = o; }
    observe(e: Element) { observed.push(e); }
    unobserve(e: Element) { unobserved.push(e); }
  });
});
afterEach(() => { vi.unstubAllGlobals(); resetLazyImg(); });

const make = () => lazyImg({ cls: 'card-cover', src: '/media/a_w960.jpg', srcset: '/media/a_w480.jpg 480w', sizes: '100vw', width: 480, height: 270 });

describe('lazyImg', () => {
  it('downloads nothing until the image comes near the viewport', () => {
    const img = make();
    expect(img.getAttribute('src')).toBeNull();
    expect(img.getAttribute('srcset')).toBeNull();
    expect(img.dataset.src).toBe('/media/a_w960.jpg');
    expect(observed).toEqual([img]);
    expect(options?.rootMargin).toBe('200px');
    expect(img.width).toBe(480); expect(img.height).toBe(270); // the box is reserved: no layout jump
  });

  it('an image that is still far away stays unloaded', () => {
    const img = make();
    cb([{ isIntersecting: false, target: img }]);
    expect(img.getAttribute('src')).toBeNull();
    expect(unobserved).toEqual([]);
  });

  it('starts the download once near, exactly once', () => {
    const img = make();
    cb([{ isIntersecting: true, target: img }]);
    expect(img.getAttribute('src')).toBe('/media/a_w960.jpg');
    expect(img.getAttribute('srcset')).toBe('/media/a_w480.jpg 480w');
    expect(img.dataset.src).toBeUndefined();
    expect(unobserved).toEqual([img]);
    img.dispatchEvent(new Event('load'));
    expect(img.classList.contains('loaded')).toBe(true);
  });

  it('a failed download still ends the placeholder state', () => {
    const img = make();
    cb([{ isIntersecting: true, target: img }]);
    img.dispatchEvent(new Event('error'));
    expect(img.classList.contains('loaded')).toBe(true);
  });

  it('without IntersectionObserver the image loads at once', () => {
    vi.stubGlobal('IntersectionObserver', undefined); resetLazyImg();
    const img = make();
    expect(img.getAttribute('src')).toBe('/media/a_w960.jpg');
  });
});
