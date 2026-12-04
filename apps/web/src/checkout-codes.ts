// Order / payment refusals on the checkout (02 §9.4, 07 §3.1, §8.1): which ones spend the waiting-room
// admission, and the buyer's message for each code (spec 04 §3.3). The guard judged the admission on the queue
// codes; a HOLD_BUDGET_EXCEEDED with details.retryAfterMs is only the spacing between holds (budget left), so
// the admission is kept and the buyer may retry after the delay. retryAfterMs null = the budget is spent.
import { ApiError } from './api.js';
import { formatDateTime } from './format.js';
import { errorMessage, type Strings } from './i18n.js';

type D = Record<string, unknown>;
type Msg = (d: D, retryAfterS: number | null) => string;

// ADMISSION_USED (GO-API-124): this admission already has a live order (one admission, one order)
const QUEUE_CODES = new Set(['ADMISSION_REQUIRED', 'ADMISSION_EXPIRED', 'ADMISSION_INVALID', 'HOLD_BUDGET_EXCEEDED', 'ADMISSION_USED']);

/** The spacing delay of a retriable HOLD_BUDGET_EXCEEDED, else null. */
export function holdRetryMs(e: unknown): number | null {
  if (!(e instanceof ApiError) || e.code !== 'HOLD_BUDGET_EXCEEDED') return null;
  const ms = e.details.retryAfterMs;
  return typeof ms === 'number' && Number.isFinite(ms) && ms >= 0 ? ms : null;
}

/** True when the refusal used the admission up: the buyer goes back through the queue. */
export function spendsAdmission(e: unknown): boolean {
  return e instanceof ApiError && QUEUE_CODES.has(e.code) && holdRetryMs(e) === null;
}

/**
 * SALES_CLOSED QUEUE_NOT_OPEN: the event has its own waiting room, scheduled and not open yet (the guard
 * refuses every order until it opens, even with the sale window open). The buyer goes to the event's
 * waiting page, which counts down to it.
 */
export function queueNotOpen(e: unknown): boolean {
  return e instanceof ApiError && e.code === 'SALES_CLOSED' && e.details.reason === 'QUEUE_NOT_OPEN';
}

/** details.opensAt of QUEUE_NOT_OPEN in Vietnam time, else null (the message then names no time). */
function opensAtText(d: D, lang: 'vi' | 'en'): string | null {
  const v = d.opensAt;
  return typeof v === 'string' && Number.isFinite(Date.parse(v)) ? formatDateTime(v, lang) : null;
}

/** The QUEUE_NOT_OPEN message (checkout and event page). */
export function queueNotOpenMessage(d: D, lang: 'vi' | 'en'): string {
  const at = opensAtText(d, lang);
  if (lang === 'en') return at ? `The queue is not open yet. Opens at ${at}.` : 'The queue is not open yet.';
  return at ? `Hàng chờ chưa mở. Mở lúc ${at}.` : 'Hàng chờ chưa mở.';
}

/** SEAT_UNAVAILABLE details.unavailableSeatIds (strings only). */
export function unavailableSeatIds(e: unknown): string[] {
  if (!(e instanceof ApiError) || e.code !== 'SEAT_UNAVAILABLE') return [];
  const v = e.details.unavailableSeatIds;
  return Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : [];
}

const num = (v: unknown): number | null => (typeof v === 'number' && Number.isFinite(v) ? v : null);
const secs = (r: number | null, d = 1) => (r && r > 0 ? r : d);

export const CHECKOUT_VI: Record<string, Msg> = {
  SOLD_OUT: () => 'Loại vé này đã bán hết.',
  INSUFFICIENT_QUANTITY: (d) => num(d.remaining) !== null ? `Chỉ còn ${num(d.remaining)} vé cho loại này.` : 'Không còn đủ vé cho số lượng bạn chọn.',
  SEAT_UNAVAILABLE: () => 'Một số ghế vừa có người chọn. Vui lòng chọn ghế khác.',
  SEATS_NOT_AVAILABLE_TOGETHER: () => 'Không còn đủ ghế liền nhau. Hãy chọn ít ghế hơn hoặc chọn từng ghế trên sơ đồ.',
  QUANTITY_LIMIT_EXCEEDED: (d) => {
    const n = num(d.limit);
    if (d.scope === 'ORDER_MIN' && n !== null) return `Loại vé này cần mua ít nhất ${n} vé mỗi đơn.`;
    if (d.scope === 'CUSTOMER_SHOW' && n !== null) return `Mỗi tài khoản chỉ được mua tối đa ${n} vé cho suất này.`;
    return n !== null ? `Mỗi đơn tối đa ${n} vé.` : 'Bạn đã chọn quá số vé cho phép.';
  },
  ACTIVE_ORDER_EXISTS: () => 'Bạn đang có một đơn chờ thanh toán cho suất này. Hãy thanh toán hoặc huỷ đơn đó.',
  ADMISSION_USED: () => 'Lượt vào này đã có một đơn hàng. Xem đơn trong mục Vé của tôi; muốn mua thêm, hãy vào lại hàng chờ.',
  SALES_CLOSED: (d) => d.reason === 'QUEUE_NOT_OPEN' ? queueNotOpenMessage(d, 'vi') : d.reason === 'STOPPED' ? 'Sự kiện đã ngừng bán.'
    : d.reason === 'NOT_STARTED' ? 'Loại vé này chưa mở bán.' : 'Loại vé này đã ngừng bán.',
  PHONE_NOT_VERIFIED: () => 'Bạn cần xác minh số điện thoại trước khi đặt vé.',
  BOT_CHECK_FAILED: () => 'Không xác minh được bạn không phải robot. Vui lòng thử lại.',
  BOT_CHECK_UNAVAILABLE: () => 'Không tải được bước xác minh. Kiểm tra mạng (hoặc trình chặn quảng cáo) rồi thử lại.',
  BOT_CHECK_PENDING: () => 'Đang chờ bước xác minh hoàn tất. Vui lòng thử lại sau giây lát.',
  /** The api's 503 BOT_CHECK_UNAVAILABLE: Cloudflare's side, not the buyer's browser (GO-API-132 review). */
  BOT_CHECK_DOWN: () => 'Bước xác minh đang tạm thời gián đoạn. Vui lòng thử lại sau giây lát.',
  INVALID_SEAT_SELECTION: () => 'Ghế đã chọn không hợp lệ cho suất này. Vui lòng chọn lại.',
  TICKET_TYPE_NOT_FOUND: () => 'Loại vé không còn tồn tại. Vui lòng tải lại trang.',
  SHOW_NOT_FOUND: () => 'Không tìm thấy suất diễn.',
  SHOW_CANCELLED: () => 'Suất diễn đã bị huỷ.',
  VALIDATION_FAILED: () => 'Lựa chọn không hợp lệ. Vui lòng kiểm tra lại.',
  IDEMPOTENCY_KEY_REQUIRED: () => 'Yêu cầu không hợp lệ. Vui lòng tải lại trang.',
  IDEMPOTENCY_KEY_REUSED: () => 'Yêu cầu bị trùng. Vui lòng thử lại.',
  IDEMPOTENCY_IN_PROGRESS: (_d, r) => `Yêu cầu trước đó đang được xử lý. Thử lại sau ${secs(r)} giây.`,
  ORDER_NOT_FOUND: () => 'Không tìm thấy đơn hàng.',
  ORDER_NOT_PENDING: () => 'Đơn hàng không còn chờ thanh toán.',
  HOLD_EXPIRED: () => 'Đơn đã hết thời gian giữ chỗ.',
  HOLD_ABOUT_TO_EXPIRE: () => 'Thời gian giữ chỗ sắp hết, không đủ để thanh toán. Vui lòng đặt lại.',
  PAYMENT_METHOD_UNAVAILABLE: () => 'Phương thức thanh toán này tạm thời không dùng được. Hãy chọn phương thức khác.',
  PAYMENT_PROVIDER_UNAVAILABLE: () => 'Cổng thanh toán đang gián đoạn. Vui lòng thử lại hoặc chọn phương thức khác.',
  PAYMENT_ATTEMPT_FAILED: () => 'Lượt thanh toán trước không tạo được. Vui lòng chọn phương thức và bấm thanh toán lại.',
  PAYMENT_FAILED: () => 'Thanh toán không thành công. Bạn chưa bị trừ tiền.',
  PAYMENT_URL_REJECTED: () => 'Cổng thanh toán trả về một địa chỉ không được phép, nên chúng tôi không chuyển bạn đi. Vui lòng liên hệ hỗ trợ kèm mã đơn.',
  TOO_MANY_ATTEMPTS: () => 'Bạn đã thử thanh toán quá nhiều lần cho đơn này.',
  ACCOUNT_BLOCKED: () => 'Tài khoản của bạn tạm thời không thể đặt vé. Vui lòng liên hệ hỗ trợ.',
};

export const CHECKOUT_EN: Record<string, Msg> = {
  SOLD_OUT: () => 'This ticket type is sold out.',
  INSUFFICIENT_QUANTITY: (d) => num(d.remaining) !== null ? `Only ${num(d.remaining)} tickets left of this type.` : 'Not enough tickets left for that quantity.',
  SEAT_UNAVAILABLE: () => 'Some seats were just taken. Please pick other seats.',
  SEATS_NOT_AVAILABLE_TOGETHER: () => 'Not enough seats together. Pick fewer seats or choose them on the map.',
  QUANTITY_LIMIT_EXCEEDED: (d) => {
    const n = num(d.limit);
    if (d.scope === 'ORDER_MIN' && n !== null) return `This ticket type needs at least ${n} per order.`;
    if (d.scope === 'CUSTOMER_SHOW' && n !== null) return `At most ${n} tickets per account for this show.`;
    return n !== null ? `At most ${n} tickets per order.` : 'Too many tickets selected.';
  },
  ACTIVE_ORDER_EXISTS: () => 'You already have an order awaiting payment for this show. Pay or cancel it first.',
  ADMISSION_USED: () => 'This turn in the queue already has an order. See it in My tickets; to buy more, join the queue again.',
  SALES_CLOSED: (d) => d.reason === 'QUEUE_NOT_OPEN' ? queueNotOpenMessage(d, 'en') : d.reason === 'STOPPED' ? 'Sales for this event have stopped.'
    : d.reason === 'NOT_STARTED' ? 'This ticket type is not on sale yet.' : 'This ticket type is no longer on sale.',
  PHONE_NOT_VERIFIED: () => 'Please verify your phone number before ordering.',
  BOT_CHECK_FAILED: () => 'We could not verify you are human. Please try again.',
  BOT_CHECK_UNAVAILABLE: () => 'The verification step could not load. Check your network (or ad blocker) and try again.',
  BOT_CHECK_PENDING: () => 'Waiting for the verification step. Try again in a moment.',
  BOT_CHECK_DOWN: () => 'The verification service is briefly unavailable. Please try again in a moment.',
  INVALID_SEAT_SELECTION: () => 'Those seats are not valid for this show. Please choose again.',
  TICKET_TYPE_NOT_FOUND: () => 'This ticket type no longer exists. Please reload the page.',
  SHOW_NOT_FOUND: () => 'Show not found.',
  SHOW_CANCELLED: () => 'This show was cancelled.',
  VALIDATION_FAILED: () => 'Invalid selection. Please check it again.',
  IDEMPOTENCY_KEY_REQUIRED: () => 'Invalid request. Please reload the page.',
  IDEMPOTENCY_KEY_REUSED: () => 'Duplicate request. Please try again.',
  IDEMPOTENCY_IN_PROGRESS: (_d, r) => `Your previous request is still being processed. Try again in ${secs(r)} s.`,
  ORDER_NOT_FOUND: () => 'Order not found.',
  ORDER_NOT_PENDING: () => 'This order is no longer awaiting payment.',
  HOLD_EXPIRED: () => 'Your hold has expired.',
  HOLD_ABOUT_TO_EXPIRE: () => 'Your hold is about to expire: not enough time left to pay. Please order again.',
  PAYMENT_METHOD_UNAVAILABLE: () => 'This payment method is unavailable right now. Choose another one.',
  PAYMENT_PROVIDER_UNAVAILABLE: () => 'The payment gateway is not responding. Try again or choose another method.',
  PAYMENT_ATTEMPT_FAILED: () => 'The previous payment attempt could not be created. Choose a method and pay again.',
  PAYMENT_FAILED: () => 'The payment did not go through. You were not charged.',
  PAYMENT_URL_REJECTED: () => 'The payment gateway answered with an address we do not allow, so we did not send you there. Please contact support with your order id.',
  TOO_MANY_ATTEMPTS: () => 'Too many payment attempts for this order.',
  ACCOUNT_BLOCKED: () => 'Your account cannot order right now. Please contact support.',
};

/** The buyer's message for a checkout failure: these codes first, then the shared ones (queue, network, …). */
export function checkoutMessage(t: Strings, e: unknown): string {
  if (e instanceof ApiError) {
    // a server-side 503 BOT_CHECK_UNAVAILABLE is Cloudflare's outage: never blame the buyer's ad-blocker
    const code = e.code === 'BOT_CHECK_UNAVAILABLE' && e.status >= 500 ? 'BOT_CHECK_DOWN' : e.code;
    const f = (t.lang === 'en' ? CHECKOUT_EN : CHECKOUT_VI)[code];
    if (f) return f(e.details, e.retryAfterS);
  }
  if (e instanceof Error && !(e instanceof ApiError) && (e.message === 'BOT_CHECK_PENDING' || e.message === 'BOT_CHECK_UNAVAILABLE')) {
    return checkoutMessage(t, new ApiError(0, e.message));
  }
  return errorMessage(t, e);
}
