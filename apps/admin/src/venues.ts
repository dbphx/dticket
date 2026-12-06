// Venues as the event form shows them: which seat map comes with a venue (seatmap/v1, uploaded per venue).
import { t } from './i18n.js';

export interface VenueOption { id: string; name: string; provinceCode?: string; seats?: number; sections?: number; zones?: number }

/** Province codes offered when staff add a venue (the public catalog filters by these two-digit codes). */
export const PROVINCES: [string, string][] = [
  ['79', 'TP. Hồ Chí Minh'], ['01', 'Hà Nội'], ['48', 'Đà Nẵng'], ['31', 'Hải Phòng'], ['92', 'Cần Thơ'],
  ['56', 'Khánh Hoà'], ['46', 'Thừa Thiên Huế'], ['68', 'Lâm Đồng'], ['77', 'Bà Rịa – Vũng Tàu'], ['22', 'Quảng Ninh'],
  ['75', 'Đồng Nai'], ['74', 'Bình Dương'],
];

export function provinceName(code: string | undefined): string {
  return PROVINCES.find(([c]) => c === code)?.[1] ?? (code ? t('venue.code', code) : '—');
}

export function hasSeatMap(v: VenueOption | undefined): boolean {
  return !!v && ((v.seats ?? 0) > 0 || (v.zones ?? 0) > 0);
}

/** "Nhà hát Hoà Bình · sơ đồ 272 ghế, 3 khu" / "Sân vận động · không sơ đồ (vé đứng)". */
export function seatMapSummary(v: VenueOption): string {
  const seats = v.seats ?? 0;
  const zones = v.zones ?? 0;
  if (seats > 0 && zones > 0) return t('venue.sumBoth', seats, String(v.sections), zones);
  if (seats > 0) return t('venue.sumSeats', seats, String(v.sections));
  if (zones > 0) return t('venue.sumZones', zones);
  return t('venue.sumNone');
}

export function venueLabel(v: VenueOption): string {
  return `${v.name} · ${seatMapSummary(v)}`;
}
