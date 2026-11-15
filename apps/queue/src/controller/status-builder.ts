import type { WrState } from '@dticket/wr-core';
import type { EventAvailability } from '../adapters/event-availability.js';
import type { WrCfg } from '../redis/store.js';

/** `GET /wr/v1/status` body (spec 06 §7.1). Prebuilt by the controller into `wr:{qid}:status`. */
export interface StatusJson {
  qid: string;
  ep: number | null;
  gen: number | null;
  state: WrState;
  hardPause: boolean;
  serving: number;
  issued: number;
  advancePerSec: number;
  opensAt: string | null;
  redeemWindowSec: number | null;
  message: { vi: string | null; en: string | null };
  events: EventAvailability[];
  updatedAt: string;
}

const MAX_EVENTS = 20;
const VN_OFFSET_MS = 7 * 3_600_000;

/** ISO-8601 in Asia/Ho_Chi_Minh (fixed +07:00, no DST). */
export function toVnIso(ms: number, withMs = false): string {
  const s = new Date(ms + VN_OFFSET_MS).toISOString(); // YYYY-MM-DDTHH:mm:ss.sssZ
  return `${withMs ? s.slice(0, 23) : s.slice(0, 19)}+07:00`;
}

export function buildStatus(
  cfg: WrCfg,
  s: { serving: number; issued: number; advancePerSec: number },
  events: EventAvailability[],
  now: number,
  qid = 'main',
): StatusJson {
  return {
    qid, ep: cfg.epoch, gen: cfg.gen, state: cfg.state, hardPause: cfg.hardPause,
    serving: s.serving, issued: s.issued, advancePerSec: Math.round(s.advancePerSec * 10) / 10,
    opensAt: toVnIso(cfg.opensAt), redeemWindowSec: cfg.redeemWindowS,
    message: { vi: cfg.messageVi, en: cfg.messageEn },
    events: events.slice(0, MAX_EVENTS),
    updatedAt: toVnIso(now, true),
  };
}

/** No live session (Review#4): served by the controller and by the HTTP layer. */
export function buildOffStatus(now: number, qid = 'main'): StatusJson {
  return {
    qid, ep: null, gen: null, state: 'OFF', hardPause: false,
    serving: 0, issued: 0, advancePerSec: 0, opensAt: null, redeemWindowSec: null,
    message: { vi: null, en: null }, events: [], updatedAt: toVnIso(now, true),
  };
}
