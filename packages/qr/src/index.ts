// Signed ticket QR (spec 03 §3.1), the TS twin of backend/internal/tickets/qr; both are pinned by
// backend/internal/tickets/qr/testdata/vectors.json. Parse + verify only: tickets are signed by the backend.
//
// Layout (big-endian): fmt(1)=0x01 ‖ flags(1, bit0 seated) ‖ kid(2) ‖ ticket_id(16) ‖ show_id(16) ‖
// ticket_type_no(2) ‖ version(1) ‖ issued_at(4, unix s) ‖ seat_len(1, ≤24) ‖ seat_label(UTF-8) ‖ sig(64);
// sig = Ed25519 over "dticket/qr/v1" ‖ every byte before sig. Text form: "DT1:" + base45.
import * as noble from '@noble/ed25519';
import { decodeBase45 } from './base45';

export { decodeBase45, encodeBase45 } from './base45';

export const PREFIX = 'DT1:';
export const DOMAIN_PREFIX = 'dticket/qr/v1';
export const MAX_SEAT_LEN = 24;
const FORMAT_V1 = 0x01;
const FLAG_SEATED = 0x01;
const HEADER_LEN = 44;
const SIG_LEN = 64;
/** The longest valid text (a 24-byte seat: 132 bytes → 198 base45 chars, plus PREFIX); longer is refused before decoding. */
export const MAX_TEXT_LEN = PREFIX.length + ((HEADER_LEN + MAX_SEAT_LEN + SIG_LEN) / 2) * 3;

export interface Payload {
  kid: number;
  ticketId: string; // lowercase canonical UUID
  showId: string;
  typeNo: number;
  version: number;
  issuedAt: number; // unix seconds
  seat: string; // '' = general admission
}

export type ParseResult = { ok: true; payload: Payload; signed: Uint8Array; sig: Uint8Array } | { ok: false; code: 'MALFORMED' };

export type VerifyCode = 'OK' | 'MALFORMED' | 'BAD_SIGNATURE' | 'UNKNOWN_KID';
export type VerifyResult =
  | { ok: true; code: 'OK'; payload: Payload }
  | { ok: false; code: Exclude<VerifyCode, 'OK'> };

/** Checks an Ed25519 signature; never throws for a bad signature (returns false). */
export type SigVerifier = (publicKey: Uint8Array, message: Uint8Array, sig: Uint8Array) => Promise<boolean>;

const MALFORMED = { ok: false, code: 'MALFORMED' } as const;
const utf8 = new TextDecoder('utf-8', { fatal: true });
const domain = new TextEncoder().encode(DOMAIN_PREFIX);

function uuidOf(b: Uint8Array): string {
  const h = Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('');
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
}

/** Decodes the QR text without checking the signature. signed = DOMAIN_PREFIX ‖ bytes before sig. */
export function parse(text: string): ParseResult {
  if (typeof text !== 'string' || text.length > MAX_TEXT_LEN || !text.startsWith(PREFIX)) return MALFORMED;
  const b = decodeBase45(text.slice(PREFIX.length));
  if (!b || b.length < HEADER_LEN + SIG_LEN) return MALFORMED;
  const seatLen = b[43]!;
  if (b[0] !== FORMAT_V1 || seatLen > MAX_SEAT_LEN || b.length !== HEADER_LEN + seatLen + SIG_LEN) return MALFORMED;
  // only bit0 is defined in v1 (bit1 = dynamic QR is P3, not built), and it must agree with seat_len
  const flags = b[1]!;
  if ((flags & ~FLAG_SEATED) !== 0 || ((flags & FLAG_SEATED) !== 0) !== seatLen > 0) return MALFORMED;
  let seat: string;
  try {
    seat = utf8.decode(b.subarray(HEADER_LEN, HEADER_LEN + seatLen));
  } catch {
    return MALFORMED;
  }
  const dv = new DataView(b.buffer, b.byteOffset, b.byteLength);
  const body = b.subarray(0, HEADER_LEN + seatLen);
  const signed = new Uint8Array(domain.length + body.length);
  signed.set(domain);
  signed.set(body, domain.length);
  return {
    ok: true,
    payload: {
      kid: dv.getUint16(2),
      ticketId: uuidOf(b.subarray(4, 20)),
      showId: uuidOf(b.subarray(20, 36)),
      typeNo: dv.getUint16(36),
      version: b[38]!,
      issuedAt: dv.getUint32(39),
      seat,
    },
    signed,
    sig: b.slice(body.length),
  };
}

/** WebCrypto Ed25519 (Node ≥ 22, current browsers). Throws if the runtime lacks Ed25519. */
export const webCryptoVerifier: SigVerifier = async (publicKey, message, sig) => {
  // copies: WebCrypto's BufferSource excludes views over a SharedArrayBuffer
  const key = await crypto.subtle.importKey('raw', new Uint8Array(publicKey), { name: 'Ed25519' }, false, ['verify']);
  return crypto.subtle.verify({ name: 'Ed25519' }, key, new Uint8Array(sig), new Uint8Array(message));
};

/** Pure-JS fallback (@noble/ed25519; its async API hashes with WebCrypto SHA-512). */
export const nobleVerifier: SigVerifier = async (publicKey, message, sig) => {
  try {
    // zip215: false = RFC 8032 strict (canonical encodings), the same rule as Go's crypto/ed25519 and WebCrypto
    return await noble.verifyAsync(sig, message, publicKey, { zip215: false });
  } catch {
    return false;
  }
};

let detected: Promise<SigVerifier> | undefined;
function defaultVerifier(): Promise<SigVerifier> {
  detected ??= (async () => {
    try {
      // any valid point works for the probe; this is the RFC 8032 test 1 public key
      const probe = Uint8Array.from(
        'd75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a'.match(/../g)!,
        (h) => parseInt(h, 16),
      );
      await crypto.subtle.importKey('raw', probe, { name: 'Ed25519' }, false, ['verify']);
      return webCryptoVerifier;
    } catch {
      return nobleVerifier;
    }
  })();
  return detected;
}

/**
 * Parses and verifies text against keys (kid -> raw 32-byte public key: every ACTIVE and RETIRED key; a
 * REVOKED kid is absent). Uses WebCrypto Ed25519 when the runtime has it, else @noble/ed25519.
 */
export async function verify(text: string, keys: Map<number, Uint8Array>, verifier?: SigVerifier): Promise<VerifyResult> {
  const r = parse(text);
  if (!r.ok) return r;
  const pub = keys.get(r.payload.kid);
  if (!pub) return { ok: false, code: 'UNKNOWN_KID' };
  let good = false;
  if (pub.length === 32) {
    try {
      good = await (verifier ?? (await defaultVerifier()))(pub, r.signed, r.sig);
    } catch {
      good = false;
    }
  }
  return good ? { ok: true, code: 'OK', payload: r.payload } : { ok: false, code: 'BAD_SIGNATURE' };
}
