import { describe, expect, it } from 'vitest';
import vectors from '../../../backend/internal/tickets/qr/testdata/vectors.json';
import {
  MAX_TEXT_LEN,
  decodeBase45,
  encodeBase45,
  nobleVerifier,
  parse,
  verify,
  webCryptoVerifier,
  type SigVerifier,
} from '../src/index';

const hex = (s: string) => Uint8Array.from(s.match(/../g) ?? [], (b) => parseInt(b, 16));
const keys = new Map(vectors.keys.map((k) => [k.kid, hex(k.publicHex)]));
const PREFIX = 'DT1:';

const backends: [string, SigVerifier | undefined][] = [
  ['default', undefined],
  ['webcrypto', webCryptoVerifier],
  ['noble', nobleVerifier],
];

describe('base45 (RFC 9285)', () => {
  const rfc: [string, string][] = [['AB', 'BB8'], ['Hello!!', '%69 VD92EX0'], ['base-45', 'UJCLQE7W581'], ['ietf!', 'QED8WEX0']];
  it.each(rfc)('%s <-> %s', (plain, enc) => {
    expect(encodeBase45(new TextEncoder().encode(plain))).toBe(enc);
    expect(new TextDecoder().decode(decodeBase45(enc)!)).toBe(plain);
  });
  it('rejects bad input', () => {
    for (const bad of ['GGW', '::', '0000', 'abc', '0']) expect(decodeBase45(bad)).toBeNull();
  });
});

describe('shared vectors', () => {
  it.each(vectors.vectors.map((v) => [v.name, v] as const))('%s parses to the Go payload and bytes', (_, v) => {
    const r = parse(v.text);
    if (!r.ok) throw new Error(`parse failed: ${r.code}`);
    expect(r.payload).toEqual(v.payload);
    const raw = hex(v.hex);
    expect(encodeBase45(raw)).toBe(v.text.slice(PREFIX.length));
    const body = raw.slice(0, raw.length - 64);
    expect(Array.from(r.signed)).toEqual([...new TextEncoder().encode('dticket/qr/v1'), ...body]);
    expect(Array.from(r.sig)).toEqual(Array.from(raw.slice(raw.length - 64)));
  });

  for (const [name, backend] of backends) {
    describe(`verify (${name})`, () => {
      it.each(vectors.vectors.map((v) => [v.name, v] as const))('%s -> OK', async (_, v) => {
        const r = await verify(v.text, keys, backend);
        expect(r).toEqual({ ok: true, code: 'OK', payload: v.payload });
      });

      it.each(vectors.invalid.map((v) => [v.name, v] as const))('invalid %s', async (_, v) => {
        const r = await verify(v.text, keys, backend);
        expect(r.ok).toBe(false);
        expect(r.code).toBe(v.code);
      });

      it('any single bit flip is refused; flips in ids or sig are BAD_SIGNATURE', async () => {
        for (const v of vectors.vectors) {
          const raw = hex(v.hex);
          for (let bit = 0; bit < raw.length * 8; bit++) {
            const b = raw.slice();
            b[bit >> 3]! ^= 1 << (bit & 7);
            const r = await verify(PREFIX + encodeBase45(b), keys, backend);
            expect(r.ok, `${v.name} bit ${bit}`).toBe(false);
            const byte = bit >> 3;
            if ((byte >= 4 && byte < 43) || byte >= raw.length - 64) {
              expect(r.code, `${v.name} bit ${bit}`).toBe('BAD_SIGNATURE');
            }
          }
        }
      }, 120_000);

      it('DT2: prefix -> MALFORMED', async () => {
        const v = vectors.vectors[0]!;
        const r = await verify('DT2:' + v.text.slice(PREFIX.length), keys, backend);
        expect(r).toEqual({ ok: false, code: 'MALFORMED' });
      });

      it('unknown kid when the key set is empty', async () => {
        const r = await verify(vectors.vectors[0]!.text, new Map(), backend);
        expect(r).toEqual({ ok: false, code: 'UNKNOWN_KID' });
      });
    });
  }
});

describe('parse', () => {
  it('caps the text length before decoding (MAX_TEXT_LEN = the longest valid text)', () => {
    const longest = Math.max(...vectors.vectors.map((v) => v.text.length));
    expect(MAX_TEXT_LEN).toBe(202);
    expect(longest).toBe(MAX_TEXT_LEN);
    expect(parse(PREFIX + '0'.repeat(MAX_TEXT_LEN))).toEqual({ ok: false, code: 'MALFORMED' });
    expect(parse(PREFIX + '0'.repeat(1_000_000))).toEqual({ ok: false, code: 'MALFORMED' });
  });
  it('refuses garbage without throwing', () => {
    for (const s of ['', 'DT1:', 'DT1:abc', 'dt1:' + vectors.vectors[0]!.text.slice(4), 'hello']) {
      expect(parse(s)).toEqual({ ok: false, code: 'MALFORMED' });
    }
  });
});
