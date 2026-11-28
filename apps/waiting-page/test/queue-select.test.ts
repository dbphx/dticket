import { describe, expect, it } from 'vitest';
import { MAIN_QID, channelName, eventParam, queuePath, statusPath, statusQid, ticketKey } from '../src/queue-select.js';

const EV = '0b9c3f6e-8f1a-4c2d-9e7b-1a2b3c4d5e6f';

describe('eventParam (the `event` query of the waiting page URL)', () => {
  it('takes a lower-case uuid', () => {
    expect(eventParam(new URLSearchParams(`return=/checkout/x&event=${EV}`))).toBe(EV);
  });

  it('ignores anything else (main behaviour)', () => {
    for (const bad of [
      '', 'main', EV.toUpperCase(), `${EV} `, `${EV}x`, EV.slice(1), EV.replace(/-/g, ''), '../../wr', `${EV}&q=main`,
      '0b9c3f6e-8f1a-4c2d-9e7b-1a2b3c4d5e6g',
    ]) {
      expect(eventParam(new URLSearchParams({ event: bad }))).toBeNull();
    }
    expect(eventParam(new URLSearchParams('return=/events'))).toBeNull();
  });
});

describe('per-queue names', () => {
  it('main keeps the legacy ticket key and channel; an event queue gets its own', () => {
    expect(ticketKey(MAIN_QID)).toBe('dt_wr_ticket');
    expect(channelName(MAIN_QID)).toBe('dt-wr');
    expect(ticketKey(EV)).toBe(`dt_wr_ticket:${EV}`);
    expect(channelName(EV)).toBe(`dt-wr:${EV}`);
  });

  it('queuePath adds ?q= except for main (byte-identical to before)', () => {
    expect(queuePath('/wr/v1/join', MAIN_QID)).toBe('/wr/v1/join');
    expect(queuePath('/wr/v1/me', EV)).toBe(`/wr/v1/me?q=${EV}`);
  });

  it('statusPath asks by event, or plain without one', () => {
    expect(statusPath(null)).toBe('/wr/v1/status');
    expect(statusPath(EV)).toBe(`/wr/v1/status?event=${EV}`);
  });

  it('statusQid: missing → main (older server); invalid → null', () => {
    expect(statusQid({})).toBe(MAIN_QID);
    expect(statusQid({ qid: 'main' })).toBe(MAIN_QID);
    expect(statusQid({ qid: EV })).toBe(EV);
    expect(statusQid({ qid: 'Main' })).toBeNull();
    expect(statusQid({ qid: '../x' })).toBeNull();
    expect(statusQid({ qid: 7 })).toBeNull();
  });
});
