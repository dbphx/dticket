// "Chuẩn bị mở bán": what an event still needs before it can be published and put on sale, in the words staff
// use, each with the editor tab that fixes it. The api stays the authority (publish answers why it refuses);
// this list only tells staff beforehand.
import { t } from './i18n.js';

export interface ReadyTicketType { mode: 'GA' | 'SEATED'; status: string; zoneCode?: string | null }
export interface ReadySection { seats: number; assigned: number; code?: string; zone?: boolean }
export interface ReadyShow { status: string; ticketTypes: ReadyTicketType[]; sections: ReadySection[] }
export interface ReadyEvent { coverMediaId: string | null; saleOpensAt: string | null; shows: ReadyShow[] }

/** The event page's tabs (#/events/{id}?tab=…). */
export type EventTab = 'overview' | 'info' | 'schedule' | 'tickets' | 'seats' | 'waiting' | 'limits' | 'risk' | 'checkin';

export interface ReadyItem { key: string; label: string; done: boolean; hint: string; tab: EventTab }

export function readiness(ev: ReadyEvent): ReadyItem[] {
  const shows = ev.shows.filter((s) => s.status !== 'CANCELLED');
  const items: ReadyItem[] = [
    { key: 'cover', label: t('ready.cover'), done: !!ev.coverMediaId, hint: t('ready.coverHint'), tab: 'info' },
    { key: 'show', label: t('ready.show'), done: shows.length > 0, hint: t('ready.showHint'), tab: 'schedule' },
    { key: 'tickets', label: t('ready.tickets'), done: shows.length > 0 && shows.every((s) => s.ticketTypes.length > 0),
      hint: t('ready.ticketsHint'), tab: 'tickets' },
  ];
  const seatSecs = (s: ReadyShow) => s.sections.filter((x) => !x.zone);
  const seated = shows.filter((s) => seatSecs(s).length > 0 || s.ticketTypes.some((t) => t.mode === 'SEATED'));
  if (seated.length) {
    const noSeats = seated.some((s) => seatSecs(s).length === 0);
    const left = seated.reduce((n, s) => n + seatSecs(s).reduce((m, x) => m + (x.seats - x.assigned), 0), 0);
    items.push({
      key: 'seats', label: t('ready.seats'), done: !noSeats && left === 0,
      hint: noSeats ? t('ready.seatsNoSeats') : t('ready.seatsLeft', left),
      tab: 'seats',
    });
  }
  // zones (standing areas sold by quantity): each one needs its "Theo khu" ticket type, or buyers cannot pick it
  const zoned = shows.filter((s) => s.sections.some((x) => x.zone));
  if (zoned.length) {
    const bare = zoned.reduce((n, s) => n + s.sections.filter((x) => x.zone && !s.ticketTypes.some((t) => t.zoneCode === x.code)).length, 0);
    items.push({ key: 'zones', label: t('ready.zones'), done: bare === 0,
      hint: t('ready.zonesHint', bare),
      tab: 'tickets' });
  }
  items.push({ key: 'saleOpens', label: t('ready.saleOpens'), done: !!ev.saleOpensAt, hint: t('ready.saleOpensHint'), tab: 'schedule' });
  return items;
}

/** A ticket code from its name: "Ghế VIP hạng 1" → "GHE-VIP-HANG-1" (A-Z, 0-9, '-', at most 20). */
export function codeFromName(name: string): string {
  return name.normalize('NFD').replace(/[̀-ͯ]/g, '').replace(/đ/gi, 'D')
    .toUpperCase().replace(/[^A-Z0-9]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 20).replace(/-+$/, '');
}
