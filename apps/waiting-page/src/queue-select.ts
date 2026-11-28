// Which queue the page waits in (per-event waiting rooms). The page asks `GET /wr/v1/status?event=<id>` (or
// plain `/wr/v1/status` without an event); the body's `qid` names the queue serving it (the event's own, or
// main) and every other call carries `?q=<qid>`. Main keeps the legacy names and URLs byte for byte, so a main
// ticket in flight survives the deploy and old tabs still talk to new ones.

export const MAIN_QID = 'main';
const LEGACY_TICKET_KEY = 'dt_wr_ticket';
const LEGACY_CHANNEL = 'dt-wr';
const EVENT_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

/** A lower-case uuid (what the server's qid of an event is). */
export function isEventId(v: unknown): v is string {
  return typeof v === 'string' && EVENT_ID.test(v);
}

/** The `event` of the page URL; anything but a lower-case uuid is ignored (main behaviour). */
export function eventParam(params: URLSearchParams): string | null {
  const v = params.get('event');
  return isEventId(v) ? v : null;
}

/** The queue a status body names: no `qid` (older server) → main; a malformed one → null (bad body). */
export function statusQid(s: { qid?: unknown }): string | null {
  if (s.qid === undefined || s.qid === null) return MAIN_QID;
  return s.qid === MAIN_QID || isEventId(s.qid) ? s.qid : null;
}

/** localStorage key of the queue's TicketView. */
export function ticketKey(qid: string): string {
  return qid === MAIN_QID ? LEGACY_TICKET_KEY : `${LEGACY_TICKET_KEY}:${qid}`;
}

/** BroadcastChannel of the queue's tabs (leader election, status, admission hand-off). */
export function channelName(qid: string): string {
  return qid === MAIN_QID ? LEGACY_CHANNEL : `${LEGACY_CHANNEL}:${qid}`;
}

/** An API path for the queue: `?q=<qid>`, none for main. */
export function queuePath(path: string, qid: string): string {
  return qid === MAIN_QID ? path : `${path}?q=${encodeURIComponent(qid)}`;
}

export function statusPath(event: string | null): string {
  return event ? `/wr/v1/status?event=${encodeURIComponent(event)}` : '/wr/v1/status';
}
