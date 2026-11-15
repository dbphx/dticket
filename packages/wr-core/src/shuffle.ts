import { createCipheriv } from 'node:crypto';

/** Deterministic uint32 stream: ChaCha20 keystream (encrypting zeros) under a 32-byte seed, zero nonce/counter. */
function* uint32Stream(seed: Buffer): Generator<number, never, void> {
  const cipher = createCipheriv('chacha20', seed, Buffer.alloc(16));
  const CHUNK = 4096;
  for (;;) {
    const block = cipher.update(Buffer.alloc(CHUNK));
    for (let o = 0; o + 4 <= block.length; o += 4) yield block.readUInt32LE(o);
  }
}

/** Uniform integer in [0, n) by rejection sampling on uint32 (no modulo bias). */
function uniform(stream: Generator<number, never, void>, n: number): number {
  const limit = Math.floor(0x1_0000_0000 / n) * n;
  for (;;) {
    const x = stream.next().value;
    if (x < limit) return x % n;
  }
}

/** Fisher-Yates driven by a ChaCha20 keystream. Returns a new array; `seed` must be 32 bytes. */
export function seededShuffle<T>(items: readonly T[], seed: Buffer): T[] {
  if (seed.length !== 32) throw new Error('seed must be 32 bytes');
  const out = [...items];
  const stream = uint32Stream(seed);
  for (let i = out.length - 1; i > 0; i--) {
    const j = uniform(stream, i + 1);
    [out[i], out[j]] = [out[j]!, out[i]!];
  }
  return out;
}
