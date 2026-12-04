// Display and input helpers. Times are entered and shown in Asia/Ho_Chi_Minh (UTC+7, no DST), whatever the
// browser's zone; the api stores instants.
import { ApiError } from './api.js';

const OFFSET_MS = 7 * 3600_000;
const p2 = (n: number) => String(n).padStart(2, '0');

/** ISO instant → `YYYY-MM-DDTHH:mm` (a datetime-local value) in Vietnam time; '' for null. */
export function toVnInput(iso: string | null | undefined): string {
  if (!iso) return '';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  const d = new Date(t + OFFSET_MS);
  return `${d.getUTCFullYear()}-${p2(d.getUTCMonth() + 1)}-${p2(d.getUTCDate())}T${p2(d.getUTCHours())}:${p2(d.getUTCMinutes())}`;
}

/** A datetime-local value read as Vietnam time → RFC 3339 with +07:00; null when empty or invalid. */
export function fromVnInput(v: string): string | null {
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(v)) return null;
  const iso = `${v}:00+07:00`;
  return Number.isNaN(Date.parse(iso)) ? null : iso;
}

/** "19:30 · 01/12/2026" in Vietnam time. */
export function formatVnTime(iso: string | null | undefined): string {
  const v = toVnInput(iso);
  if (!v) return '—';
  const [date, time] = v.split('T');
  const [y, m, d] = date!.split('-');
  return `${time} · ${d}/${m}/${y}`;
}

const vnd = new Intl.NumberFormat('vi-VN', { style: 'currency', currency: 'VND', maximumFractionDigits: 0 });

export function formatVnd(n: number): string {
  return vnd.format(n);
}

/** "1.500.000 ₫" / "300000" → 1500000; null when there is no number. */
export function parseVnd(s: string): number | null {
  const digits = s.replace(/[^\d]/g, '');
  return digits ? Number(digits) : null;
}

const STATUS: Record<string, string> = {
  DRAFT: 'Bản nháp',
  PUBLISHED: 'Đã xuất bản',
  ON_SALE: 'Đang bán',
  SOLD_OUT: 'Hết vé',
  ENDED: 'Đã kết thúc',
  CANCELLED: 'Đã huỷ',
  SCHEDULED: 'Đã lên lịch',
  ACTIVE: 'Đang bán',
  PAUSED: 'Tạm dừng',
  HIDDEN: 'Ẩn',
};

export function statusLabel(s: string): string {
  return STATUS[s] ?? s;
}

const MISSING: Record<string, string> = {
  SCHEDULED_SHOW: 'ít nhất một suất diễn',
  ACTIVE_TICKET_TYPE: 'ít nhất một loại vé đang bán',
  SALE_OPENS_AT: 'giờ mở bán',
  SEATS_NOT_MATERIALIZED: 'tạo ghế cho suất có loại vé chọn ghế',
  SEATS_UNASSIGNED: 'gán loại vé (hoặc chặn) cho mọi ghế',
  COVER: 'ảnh bìa',
};

const MESSAGES: Record<string, string> = {
  UNAUTHENTICATED: 'Chưa đăng nhập với tư cách nhân viên.',
  EVENT_NOT_FOUND: 'Không tìm thấy sự kiện.',
  SHOW_NOT_FOUND: 'Không tìm thấy suất diễn.',
  TICKET_TYPE_NOT_FOUND: 'Không tìm thấy loại vé.',
  SLUG_TAKEN: 'Đường dẫn (slug) này đã được dùng, bởi sự kiện khác hoặc là link cũ của sự kiện khác.',
  CODE_TAKEN: 'Mã loại vé đã có trong suất này.',
  ID_CONFLICT: 'Một lần gửi trước có thể đã được lưu. Tải lại trang để kiểm tra trước khi tạo lại.',
  EVENT_NOT_EDITABLE: 'Sự kiện đã kết thúc hoặc đã huỷ, không sửa được.',
  SHOW_NOT_EDITABLE: 'Suất diễn không còn ở trạng thái lên lịch.',
  INVALID_STATE_TRANSITION: 'Không chuyển được sang trạng thái này.',
  TICKET_TYPE_IN_USE: 'Loại vé đã có người giữ/mua hoặc đã mở bán: hãy tạm dừng thay vì xoá.',
  UNSUPPORTED_MEDIA_TYPE: 'Yêu cầu không hợp lệ.',
  BUSY: 'Hệ thống đang bận, thử lại sau giây lát.',
  ADMIN_BUSY_RETRY: 'Sự kiện đang có nhiều khách mua nên chưa khoá được để sửa. Vui lòng thử lại sau vài giây.',
  VENUE_NOT_FOUND: 'Không tìm thấy địa điểm.',
  PAYLOAD_TOO_LARGE: 'Tệp sơ đồ ghế lớn hơn 2 MB.',
  SEATMAP_IN_USE: 'Đã có ghế đang giữ hoặc đã bán ở một suất tại địa điểm này: không thay sơ đồ được.',
  SEATMAP_MISSING: 'Địa điểm chưa có sơ đồ ghế: tải sơ đồ (JSON) lên trước.',
  SEATS_IN_USE: 'Suất đã có ghế đang giữ hoặc đã bán: không tạo lại ghế được.',
  TICKET_TYPE_NOT_SEATED: 'Chỉ gán được loại vé chọn ghế (SEATED).',
  MEDIA_TYPE: 'Chỉ nhận ảnh JPEG, PNG hoặc WebP (nội dung tệp phải đúng định dạng).',
  MEDIA_TOO_LARGE: 'Ảnh lớn hơn 10 MB.',
  MEDIA_INVALID: 'Ảnh không đọc được, hoặc nhỏ hơn 320×180 / lớn hơn 8000 px mỗi chiều.',
  MEDIA_NOT_FOUND: 'Không tìm thấy ảnh.',
  MEDIA_NOT_READY: 'Ảnh chưa xử lý xong (hoặc đã bị từ chối).',
  MEDIA_NOT_UPLOADED: 'Ảnh chưa được tải lên kho, thử lại.',
  MEDIA_UNAVAILABLE: 'Máy chủ chưa cấu hình kho ảnh: chưa tải ảnh lên được.',
  MEDIA_ABANDONED: 'Ảnh chưa được tải lên xong trong 24 giờ, hãy chọn lại.',
  MEDIA_TIMEOUT: 'Xử lý ảnh quá lâu, thử tải lại.',
  UPLOAD_FAILED: 'Kho ảnh từ chối tệp tải lên (link tải hết hạn hoặc tệp đã thay đổi), thử lại.',
  COVER_REQUIRED: 'Sự kiện đã xuất bản phải có ảnh bìa: chọn ảnh khác thay vì xoá.',
  RISK_FLAG_NOT_FOUND: 'Không tìm thấy cờ.',
  RISK_FLAG_NOT_OPEN: 'Cờ này đã được người khác xử lý.',
  CUSTOMER_NOT_FOUND: 'Tài khoản khách không còn tồn tại.',
  EVENTLOG_UNAVAILABLE: 'Kho nhật ký sự kiện đang không truy cập được, thử lại sau ít phút. Việc bán vé không bị ảnh hưởng.',
  REPORT_TIMEOUT: 'Báo cáo mất quá nhiều thời gian: thu hẹp bộ lọc (chọn sự kiện hoặc khoảng ngày ngắn hơn) rồi thử lại.',
};

/** A Vietnamese explanation of an API (or network) error, with the details that matter. */
export function errorMessage(e: unknown): string {
  if (!(e instanceof ApiError)) return 'Mất kết nối tới máy chủ, thử lại.';
  const d = e.details ?? {};
  switch (e.code) {
    case 'CAPACITY_BELOW_COMMITTED':
      return `Sức chứa không được nhỏ hơn số vé đang giữ và đã bán (${String(d.committed)}).`;
    case 'PUBLISH_PRECONDITION': {
      const missing = Array.isArray(d.missing) ? (d.missing as string[]).map((m) => MISSING[m] ?? m) : [];
      return `Chưa xuất bản được, còn thiếu: ${missing.join(', ')}.`;
    }
    case 'SEATMAP_INVALID': {
      const issues = Array.isArray(d.issues) ? (d.issues as string[]) : [];
      return `Tệp sơ đồ ghế chưa hợp lệ (${issues.length} lỗi): ${issues.slice(0, 5).join('; ')}${issues.length > 5 ? '; …' : ''}`;
    }
    case 'EXPORT_TOO_LARGE':
      return `Quá nhiều dòng để xuất một lần (tối đa ${Number(d.maxRows ?? 50000).toLocaleString('vi-VN')} vé): thu hẹp bộ lọc theo sự kiện hoặc khoảng ngày.`;
    case 'VALIDATION_FAILED': {
      const issues = Array.isArray(d.issues) ? (d.issues as string[]) : [];
      return issues.length ? `Dữ liệu chưa hợp lệ: ${issues.join('; ')}` : 'Dữ liệu chưa hợp lệ.';
    }
  }
  if (MESSAGES[e.code]) return MESSAGES[e.code]!;
  // 429 / 503 (rate limit, overload, failover): say how long to wait when the server named it
  const wait = e.retryAfterS ?? (typeof d.retryAfter === 'number' ? d.retryAfter : null);
  const after = wait ? `thử lại sau ${Math.ceil(wait)} giây` : 'thử lại sau ít phút';
  if (e.status === 429 || e.code === 'RATE_LIMITED') return `Thao tác quá nhanh, ${after}.`;
  if (e.status === 503 || e.code === 'SERVICE_UNAVAILABLE') return `Hệ thống đang quá tải, ${after}.`;
  // no JSON error body: an nginx page (413 above its body limit, 502/504 while the api restarts)
  if (e.code === `HTTP_${e.status}`) {
    if (e.status === 413) return 'Tệp gửi lên quá lớn, máy chủ từ chối (tối đa 2 MB cho sơ đồ ghế).';
    if (e.status >= 500) return `Máy chủ đang gặp sự cố (lỗi ${e.status}), thử lại sau.`;
    return `Máy chủ từ chối yêu cầu (lỗi ${e.status}).`;
  }
  return `Lỗi ${e.status}: ${e.code}`;
}
