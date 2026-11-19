// Wire shapes of the queue API (spec 06 §7.1–7.5; backend/internal/wr/httpapi).

export type WrState = 'OFF' | 'PREQUEUE' | 'OPENING' | 'ACTIVE' | 'PAUSED' | 'DRAINING' | 'RECOVERING';
export type EntryStatus = 'PRE' | 'WAITING' | 'ADMITTED' | 'USED_UP' | 'ABANDONED' | 'EXPIRED' | 'REVOKED';

export interface EventAvailability {
  eventId: string;
  slug: string;
  title: string;
  status: 'AVAILABLE' | 'LOW' | 'SOLD_OUT';
}

/** `GET /wr/v1/status` (§7.1). */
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

/** `POST /wr/v1/join` 200 (§7.2). */
export interface JoinResp {
  ticket: string;
  status: EntryStatus;
  seq: number | null;
  admission: string | null;
  pollAfterMs?: number;
}

/** `GET /wr/v1/me` 200 (§7.4). */
export type MeResp = JoinResp;

/** `POST /wr/v1/redeem` 200 (§7.3). */
export interface RedeemResp {
  admission: string;
  expiresAt: string;
}

/**
 * What the page knows about its own place in the queue, shared between tabs via localStorage and keyed by
 * the account (`sub`). Never holds the admission JWT.
 */
export interface TicketView {
  sub?: string | null;
  ticket: string;
  seq: number | null;
  status: EntryStatus;
}
