import { describe, expect, it } from 'vitest';
import { decodeFrame, makeDecoder, type Detector } from '../src/decode.js';
import fixture from './qr-fixture.json';

/** The fixture QR (made with the buyer page's generator) as an RGBA frame: `scale` px a module, a quiet zone, grey around. */
function frame(scale = 6, quiet = 4, margin = 40): ImageData {
  const n = fixture.rows.length;
  const side = (n + 2 * quiet) * scale + 2 * margin;
  const data = new Uint8ClampedArray(side * side * 4).fill(128);
  const put = (x: number, y: number, v: number) => { const i = (y * side + x) * 4; data[i] = data[i + 1] = data[i + 2] = v; data[i + 3] = 255; };
  for (let y = margin; y < side - margin; y++) for (let x = margin; x < side - margin; x++) put(x, y, 255);
  fixture.rows.forEach((row, r) => [...row].forEach((c, col) => {
    if (c !== '1') return;
    for (let dy = 0; dy < scale; dy++) for (let dx = 0; dx < scale; dx++) put(margin + (quiet + col) * scale + dx, margin + (quiet + r) * scale + dy, 0);
  }));
  return { data, width: side, height: side, colorSpace: 'srgb' } as ImageData;
}

describe('decodeFrame', () => {
  it('reads a ticket QR with jsqr when there is no BarcodeDetector', async () => {
    expect(await decodeFrame(makeDecoder(), frame())).toBe(fixture.text);
    expect(await decodeFrame(makeDecoder(), frame(4, 4, 10))).toBe(fixture.text);
  });

  it('a blank frame is null', async () => {
    const blank = { data: new Uint8ClampedArray(200 * 200 * 4).fill(200), width: 200, height: 200, colorSpace: 'srgb' } as ImageData;
    expect(await decodeFrame(makeDecoder(), blank)).toBeNull();
  });

  it('uses the native detector when there is one, and falls back to jsqr for good once it throws', async () => {
    let calls = 0;
    class Native implements Detector {
      constructor(public o: { formats: string[] }) { expect(o.formats).toEqual(['qr_code']); }
      async detect(): Promise<{ rawValue: string }[]> { calls++; return calls === 1 ? [{ rawValue: 'NATIVE' }] : (() => { throw new Error('boom'); })(); }
    }
    const d = makeDecoder(Native);
    expect(await decodeFrame(d, frame())).toBe('NATIVE');
    expect(await decodeFrame(d, frame())).toBe(fixture.text); // threw → jsqr
    expect(await decodeFrame(d, frame())).toBe(fixture.text);
    expect(calls).toBe(2); // not asked again
  });

  it('a constructor that throws (formats unsupported) means no native detector', () => {
    class Bad { constructor() { throw new Error('no qr_code'); } }
    expect(makeDecoder(Bad as unknown as new (o: { formats: string[] }) => Detector).native).toBeNull();
  });
});
