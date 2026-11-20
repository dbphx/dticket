// UI strings. Vietnamese is the default; English when navigator.language says so (as the waiting page).
import { ApiError } from './api.js';

type D = Record<string, unknown>;

export interface Strings {
  lang: 'vi' | 'en';
  nav: { events: string; login: string; logout: string };
  login: {
    title: string;
    lead: string;
    destination: string;
    destinationHint: string;
    send: string;
    sending: string;
    codeTitle: string;
    codeLead: (dest: string) => string;
    code: string;
    verify: string;
    verifying: string;
    resendIn: (s: string) => string;
    resend: string;
    change: string;
    checking: string;
    stubLabel: string;
    boardLabel: string;
    boardWaiting: string;
    boardSent: string;
  };
  events: {
    title: string;
    lead: string;
    empty: string;
    from: (price: string) => string;
    onSale: string;
  };
  event: {
    back: string;
    by: (org: string) => string;
    shows: string;
    tickets: string;
    available: string;
    soldOut: string;
    buy: string;
    from: (price: string) => string;
    notOnSale: string;
    opensAt: (when: string) => string;
    soldOutAll: string;
    about: string;
    notFound: string;
    loadFailed: string;
    notFoundLead: string;
    seeOthers: string;
    queueNote: string;
  };
  checkout: {
    title: string;
    creating: string;
    created: string;
    orderLabel: string;
    statusLabel: string;
    pending: string;
    createdLead: string;
    failed: string;
    toQueue: string;
    retry: string;
    backToEvents: string;
  };
  loading: string;
  errors: Record<string, (d: D, retryAfterS: number | null) => string>;
  network: string;
  generic: (ref: string) => string;
}

function waitVi(s: number): string {
  return s >= 120 ? `${Math.ceil(s / 60)} phút` : `${s} giây`;
}

function waitEn(s: number): string {
  return s >= 120 ? `${Math.ceil(s / 60)} min` : `${s} s`;
}

/** Seconds to wait after a hold spacing refusal: Retry-After, else ceil(retryAfterMs / 1000), at least 1. */
const holdWait = (ms: number, r: number | null): number => (r && r > 0 ? r : Math.max(1, Math.ceil(ms / 1000)));

const retryOf = (d: D, r: number | null): number => {
  const v = typeof d.retryAfter === 'number' ? d.retryAfter : r;
  return v && v > 0 ? v : 60;
};

const queueVi = () => 'Sự kiện đang đông, bạn cần vào hàng chờ.';
const queueEn = () => 'This event is busy: please go through the waiting room.';

export const VI: Strings = {
  lang: 'vi',
  nav: { events: 'Sự kiện', login: 'Đăng nhập', logout: 'Đăng xuất' },
  login: {
    title: 'Đăng nhập',
    lead: 'Nhận mã một lần qua email hoặc tin nhắn. Không cần mật khẩu.',
    destination: 'Email hoặc số điện thoại',
    destinationHint: 'Số điện thoại Việt Nam, ví dụ 0912 345 678',
    send: 'Gửi mã',
    sending: 'Đang gửi…',
    codeTitle: 'Nhập mã xác thực',
    codeLead: (d) => `Mã gồm 6 số đã được gửi tới ${d}.`,
    code: 'Mã 6 số',
    verify: 'Xác nhận',
    verifying: 'Đang kiểm tra…',
    resendIn: (s) => `Gửi lại sau ${s}s`,
    resend: 'Gửi lại mã',
    change: 'Đổi email/số điện thoại',
    checking: 'Đang kiểm tra phiên đăng nhập…',
    stubLabel: 'Vé vào cửa',
    boardLabel: 'Trạng thái',
    boardWaiting: 'CHỜ MÃ',
    boardSent: 'ĐÃ GỬI',
  },
  events: {
    title: 'Sự kiện đang mở bán',
    lead: 'Chọn sự kiện để xem suất diễn và loại vé.',
    empty: 'Hiện chưa có sự kiện nào đang mở bán.',
    from: (p) => `Từ ${p}`,
    onSale: 'Đang bán',
  },
  event: {
    back: '← Tất cả sự kiện',
    by: (o) => `Tổ chức bởi ${o}`,
    shows: 'Suất diễn',
    tickets: 'Loại vé',
    available: 'Còn vé',
    soldOut: 'Hết vé',
    buy: 'Mua vé',
    from: (p) => `Từ ${p}`,
    notOnSale: 'Chưa mở bán',
    opensAt: (w) => `Mở bán lúc ${w}`,
    soldOutAll: 'Đã bán hết',
    about: 'Giới thiệu',
    notFound: 'Không tìm thấy sự kiện',
    loadFailed: 'Không tải được sự kiện',
    notFoundLead: 'Sự kiện đã bị gỡ hoặc chưa được công bố.',
    seeOthers: 'Xem các sự kiện khác',
    queueNote: 'Khi đông người, bạn sẽ vào phòng chờ trước khi mua.',
  },
  checkout: {
    title: 'Tạo đơn hàng',
    creating: 'Đang tạo đơn…',
    created: 'Đã tạo đơn',
    orderLabel: 'Mã đơn',
    statusLabel: 'Trạng thái',
    pending: 'CHỜ THANH TOÁN',
    createdLead: 'Đơn hàng đang chờ thanh toán. Bước thanh toán sẽ có trong bản sau.',
    failed: 'Không tạo được đơn',
    toQueue: 'Vào hàng chờ',
    retry: 'Thử lại',
    backToEvents: 'Về danh sách sự kiện',
  },
  loading: 'Đang tải…',
  errors: {
    OTP_INVALID: (d) => typeof d.attemptsLeft === 'number' ? `Mã không đúng. Còn ${d.attemptsLeft} lần thử.` : 'Mã không đúng.',
    OTP_EXPIRED: () => 'Mã đã hết hạn. Hãy gửi lại mã mới.',
    OTP_LOCKED: (d, r) => `Bạn nhập sai quá nhiều lần. Thử lại sau ${waitVi(retryOf(d, r))}.`,
    OTP_ATTEMPTS_EXCEEDED: () => 'Bạn nhập sai quá nhiều lần.',
    RATE_LIMITED: (d, r) => `Bạn thao tác quá nhanh. Thử lại sau ${waitVi(retryOf(d, r))}.`,
    VALIDATION_FAILED: () => 'Email hoặc số điện thoại không hợp lệ. SMS chỉ gửi tới số Việt Nam (+84).',
    ADMISSION_REQUIRED: queueVi,
    ADMISSION_EXPIRED: queueVi,
    ADMISSION_INVALID: queueVi,
    HOLD_BUDGET_EXCEEDED: (d, r) => typeof d.retryAfterMs === 'number'
      ? `Bạn đặt quá nhanh. Thử lại sau ${waitVi(holdWait(d.retryAfterMs, r))}.`
      : 'Bạn đã thử đặt quá nhiều lần với lượt vào này. Hãy vào lại hàng chờ.',
    INVENTORY_BUSY: (_d, r) => `Hệ thống đang bận. Thử lại sau ${waitVi(r && r > 0 ? r : 1)}.`,
    EVENT_NOT_FOUND: () => 'Không tìm thấy sự kiện.',
    REFRESH_INVALID: () => 'Phiên đăng nhập đã hết. Vui lòng đăng nhập lại.',
    UNAUTHENTICATED: () => 'Vui lòng đăng nhập lại.',
  },
  network: 'Mất kết nối. Kiểm tra mạng rồi thử lại.',
  generic: (ref) => `Đã có lỗi xảy ra. Mã tham chiếu: ${ref}.`,
};

export const EN: Strings = {
  lang: 'en',
  nav: { events: 'Events', login: 'Sign in', logout: 'Sign out' },
  login: {
    title: 'Sign in',
    lead: 'Get a one-time code by email or text message. No password.',
    destination: 'Email or phone number',
    destinationHint: 'Vietnamese mobile number, e.g. 0912 345 678',
    send: 'Send code',
    sending: 'Sending…',
    codeTitle: 'Enter your code',
    codeLead: (d) => `We sent a 6-digit code to ${d}.`,
    code: '6-digit code',
    verify: 'Confirm',
    verifying: 'Checking…',
    resendIn: (s) => `Resend in ${s}s`,
    resend: 'Resend code',
    change: 'Use another email or phone',
    checking: 'Checking your session…',
    stubLabel: 'Admit one',
    boardLabel: 'Status',
    boardWaiting: 'NO CODE',
    boardSent: 'SENT',
  },
  events: {
    title: 'Events on sale',
    lead: 'Pick an event to see its shows and tickets.',
    empty: 'No events are on sale right now.',
    from: (p) => `From ${p}`,
    onSale: 'On sale',
  },
  event: {
    back: '← All events',
    by: (o) => `By ${o}`,
    shows: 'Shows',
    tickets: 'Tickets',
    available: 'Available',
    soldOut: 'Sold out',
    buy: 'Buy tickets',
    from: (p) => `From ${p}`,
    notOnSale: 'Not on sale yet',
    opensAt: (w) => `Sale opens ${w}`,
    soldOutAll: 'Sold out',
    about: 'About',
    notFound: 'Event not found',
    loadFailed: 'Could not load the event',
    notFoundLead: 'This event was removed or is not published yet.',
    seeOthers: 'See other events',
    queueNote: 'When it is busy you go through the waiting room first.',
  },
  checkout: {
    title: 'Create order',
    creating: 'Creating your order…',
    created: 'Order created',
    orderLabel: 'Order',
    statusLabel: 'Status',
    pending: 'AWAITING PAYMENT',
    createdLead: 'Your order is awaiting payment. Payment comes in a later version.',
    failed: 'Could not create the order',
    toQueue: 'Go to the waiting room',
    retry: 'Try again',
    backToEvents: 'Back to events',
  },
  loading: 'Loading…',
  errors: {
    OTP_INVALID: (d) => typeof d.attemptsLeft === 'number'
      ? `Wrong code. ${d.attemptsLeft} attempt${d.attemptsLeft === 1 ? '' : 's'} left.` : 'Wrong code.',
    OTP_EXPIRED: () => 'The code has expired. Request a new one.',
    OTP_LOCKED: (d, r) => `Too many wrong codes. Try again in ${waitEn(retryOf(d, r))}.`,
    OTP_ATTEMPTS_EXCEEDED: () => 'Too many wrong codes.',
    RATE_LIMITED: (d, r) => `Too many attempts. Try again in ${waitEn(retryOf(d, r))}.`,
    VALIDATION_FAILED: () => 'Invalid email or phone number. Text messages go to Vietnamese (+84) numbers only.',
    ADMISSION_REQUIRED: queueEn,
    ADMISSION_EXPIRED: queueEn,
    ADMISSION_INVALID: queueEn,
    HOLD_BUDGET_EXCEEDED: (d, r) => typeof d.retryAfterMs === 'number'
      ? `Too many order attempts in a row. Try again in ${waitEn(holdWait(d.retryAfterMs, r))}.`
      : 'Too many order attempts with this admission. Please queue again.',
    INVENTORY_BUSY: (_d, r) => `Checkout is busy. Try again in ${waitEn(r && r > 0 ? r : 1)}.`,
    EVENT_NOT_FOUND: () => 'Event not found.',
    REFRESH_INVALID: () => 'Your session has ended. Please sign in again.',
    UNAUTHENTICATED: () => 'Please sign in again.',
  },
  network: 'Connection lost. Check your network and try again.',
  generic: (ref) => `Something went wrong. Reference: ${ref}.`,
};

export function pickStrings(language: string | undefined | null): Strings {
  return language && /^en\b/i.test(language) ? EN : VI;
}

/** Spec 04 §3.3: code → message; unknown → generic message with the code as reference. */
export function errorMessage(t: Strings, e: unknown): string {
  if (!(e instanceof ApiError)) return t.generic('UNKNOWN');
  if (e.code === 'NETWORK') return t.network;
  const f = t.errors[e.code];
  return f ? f(e.details, e.retryAfterS) : t.generic(e.code);
}
