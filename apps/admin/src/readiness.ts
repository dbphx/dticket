// "Chuẩn bị mở bán": what an event still needs before it can be published and put on sale, in the words staff
// use, each with the editor tab that fixes it. The api stays the authority (publish answers why it refuses);
// this list only tells staff beforehand.

export interface ReadyTicketType { mode: 'GA' | 'SEATED'; status: string }
export interface ReadySection { seats: number; assigned: number }
export interface ReadyShow { status: string; ticketTypes: ReadyTicketType[]; sections: ReadySection[] }
export interface ReadyEvent { coverMediaId: string | null; saleOpensAt: string | null; shows: ReadyShow[] }

/** The event page's tabs (#/events/{id}?tab=…). */
export type EventTab = 'overview' | 'info' | 'schedule' | 'tickets' | 'seats' | 'waiting' | 'limits' | 'risk';

export interface ReadyItem { key: string; label: string; done: boolean; hint: string; tab: EventTab }

export function readiness(ev: ReadyEvent): ReadyItem[] {
  const shows = ev.shows.filter((s) => s.status !== 'CANCELLED');
  const items: ReadyItem[] = [
    { key: 'cover', label: 'Ảnh bìa', done: !!ev.coverMediaId, hint: 'Tải ảnh bìa ở tab Thông tin.', tab: 'info' },
    { key: 'show', label: 'Ít nhất một suất diễn', done: shows.length > 0, hint: 'Thêm suất diễn ở tab Thời gian & suất diễn.', tab: 'schedule' },
    { key: 'tickets', label: 'Mỗi suất có loại vé', done: shows.length > 0 && shows.every((s) => s.ticketTypes.length > 0),
      hint: 'Thêm loại vé cho từng suất ở tab Loại vé & giá.', tab: 'tickets' },
  ];
  const seated = shows.filter((s) => s.sections.length > 0 || s.ticketTypes.some((t) => t.mode === 'SEATED'));
  if (seated.length) {
    const noSeats = seated.some((s) => s.sections.length === 0);
    const left = seated.reduce((n, s) => n + s.sections.reduce((m, x) => m + (x.seats - x.assigned), 0), 0);
    items.push({
      key: 'seats', label: 'Ghế đã gán giá', done: !noSeats && left === 0,
      hint: noSeats ? 'Có suất bán vé chọn ghế nhưng chưa tạo ghế từ sơ đồ.' : `Còn ${left} ghế chưa gán loại vé: chọn khu trên sơ đồ ở tab Sơ đồ ghế.`,
      tab: 'seats',
    });
  }
  items.push({ key: 'saleOpens', label: 'Giờ mở bán', done: !!ev.saleOpensAt, hint: 'Đặt giờ mở bán ở tab Thời gian & suất diễn.', tab: 'schedule' });
  return items;
}

/** A ticket code from its name: "Ghế VIP hạng 1" → "GHE-VIP-HANG-1" (A-Z, 0-9, '-', at most 20). */
export function codeFromName(name: string): string {
  return name.normalize('NFD').replace(/[̀-ͯ]/g, '').replace(/đ/gi, 'D')
    .toUpperCase().replace(/[^A-Z0-9]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 20).replace(/-+$/, '');
}
