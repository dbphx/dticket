// UI strings. Vietnamese is the default; English when the buyer picks EN (lang.ts, the VI / EN switch).

export interface Strings {
  lang: 'vi' | 'en';
  docTitle: string;
  admittedTitle: string;
  countdown: (mmss: string) => string;
  prequeueNote: string;
  inPrequeue: string;
  join: string;
  rejoin: string;
  toEvent: string;
  leave: string;
  leaveConfirm: string;
  leaveYes: string;
  leaveNo: string;
  left: string;
  /** Sent back from the checkout: the admission's time ran out (checkout `&expired=1`). */
  requeued: string;
  opening: string;
  joinPrompt: string;
  position: (n: string) => string;
  eta: (lo: number, hi: number) => string;
  etaUnderMinute: string;
  etaLabel: string;
  called: string;
  calledDetail: string;
  /** Called, but the checkout already has its maximum of buyers. */
  calledFull: string;
  calledFullDetail: (maxActive: number | null) => string;
  /** QUEUE_AHEAD: a place is kept for someone with a lower number (GO-API-142). */
  calledAheadDetail: string;
  otherTab: string;
  openHere: string;
  admitted: string;
  paused: string;
  pausedDetail: string;
  /** A hard pause the queue set by itself (a technical fault; state still ACTIVE): it resumes by itself. */
  pausedTechDetail: string;
  draining: string;
  reconnecting: string;
  reconnectingDetail: string;
  revoked: string;
  expired: string;
  expiredDetail: string;
  /** USED_UP: the turn is finished (paid, given back, or ran out); a neutral "join again to buy more". */
  usedUp: string;
  usedUpDetail: string;
  off: string;
  /** The queue this page waited in went OFF: staff switched the event's waiting room off. */
  gateOff: string;
  /** An event's queue, scheduled, not open yet. */
  scheduled: (time: string) => string;
  dontReload: string;
  soldOut: string;
  low: string;
  progressLabel: string;
  /** The bubble over Bé Tích on the progress bar when the turn is near (walker.ts). */
  almostTurn: string;
  room: string;
  yourNumber: string;
  nowServing: string;
  errors: Record<string, string>;
  genericError: string;
  /** 429: too fast, try again in `s` seconds. */
  rateLimited: (s: number) => string;
  /** 503 SERVICE_UNAVAILABLE: overloaded, try again in `s` seconds (null: none named). */
  overloaded: (s: number | null) => string;
  /** The wait shown in an error is over. */
  canRetry: string;
  /** The close button of the error bar (error-visible.ts): its accessible name. */
  closeError: string;
  /** The verification step before the queue (Turnstile, GO-API-132): running, invisible to the buyer. */
  botChecking: string;
  /** Cloudflare wants the buyer to tick the check below. */
  botInteractive: string;
  /** Called, the verification was refused: try it again now (the automatic retry waits a few seconds). */
  retryCheck: string;
}

function waitVi(s: number): string {
  return s >= 120 ? `${Math.ceil(s / 60)} phút` : `${s} giây`;
}

function waitEn(s: number): string {
  return s >= 120 ? `${Math.ceil(s / 60)} min` : `${s} s`;
}

export const VI: Strings = {
  lang: 'vi',
  docTitle: 'Phòng chờ — DTicket',
  admittedTitle: '✅ Đến lượt bạn — DTicket',
  countdown: (t) => `Còn ${t} tới giờ mở bán`,
  prequeueNote: 'Vào sớm không có lợi thế — mọi người vào trước giờ mở được xếp ngẫu nhiên',
  inPrequeue: 'Bạn đã ở trong hàng chờ. Khi mở bán, bạn sẽ được xếp thứ tự.',
  join: 'Vào hàng chờ',
  rejoin: 'Vào lại hàng chờ',
  toEvent: 'Về trang sự kiện',
  leave: 'Rời hàng',
  leaveConfirm: 'Rời hàng? Bạn sẽ mất lượt hiện tại và phải xếp lại từ cuối.',
  leaveYes: 'Rời hàng',
  leaveNo: 'Ở lại',
  left: 'Bạn đã rời hàng chờ.',
  requeued: 'Hết thời gian mua vé. Bấm "Vào lại hàng chờ" nếu muốn mua tiếp.',
  opening: 'Đang xếp thứ tự…',
  joinPrompt: 'Vào hàng chờ để mua vé.',
  position: (n) => `Có ${n} người trước bạn`,
  eta: (lo, hi) => `khoảng ${lo}–${hi} phút`,
  etaUnderMinute: 'dưới 1 phút',
  etaLabel: 'Thời gian chờ ước tính',
  called: 'Đến lượt bạn!',
  calledDetail: 'Đang chuyển bạn tới trang mua vé…',
  calledFull: 'Sắp tới lượt bạn',
  calledFullDetail: (n) => `Trang mua vé đang đủ người${n ? ` (tối đa ${n} người cùng lúc)` : ''}. Bạn sẽ được vào ngay khi có người mua xong hoặc hết thời gian, đừng tải lại trang.`,
  calledAheadDetail: 'Người có số nhỏ hơn bạn đang vào trang mua vé trước. Bạn là người kế tiếp và sẽ được vào ngay khi có chỗ trống, đừng tải lại trang.',
  otherTab: 'Đã mở trang thanh toán ở tab khác',
  openHere: 'Mở ở tab này',
  admitted: 'Đến lượt bạn!',
  paused: 'Tạm dừng cho vào',
  pausedDetail: 'Ban tổ chức đang tạm dừng. Bạn vẫn giữ nguyên vị trí.',
  pausedTechDetail: 'Hàng chờ tạm dừng do sự cố kỹ thuật, sẽ tự tiếp tục — bạn không mất chỗ.',
  draining: 'Hàng chờ đã đóng, không nhận thêm người mới.',
  reconnecting: 'Đang kết nối lại…',
  reconnectingDetail: 'Bạn không mất lượt. Trang sẽ tự cập nhật.',
  revoked: 'Quyền vào hàng của bạn đã bị thu hồi.',
  expired: 'Lượt của bạn đã hết hạn.',
  expiredDetail: 'Bạn có thể vào lại hàng chờ.',
  usedUp: 'Lượt mua của bạn đã kết thúc.',
  usedUpDetail: 'Xếp hàng lại để mua tiếp.',
  off: 'Phòng chờ đang tắt.',
  gateOff: 'Phòng chờ đã tắt — bạn có thể mua ngay.',
  scheduled: (time) => `Hàng chờ chưa mở. Mở lúc ${time}.`,
  dontReload: 'Đừng tải lại trang — bạn sẽ không mất lượt.',
  soldOut: 'Hết vé',
  low: 'Sắp hết',
  progressLabel: 'Tiến độ hàng chờ',
  almostTurn: 'Sắp tới lượt!',
  room: 'Phòng chờ',
  yourNumber: 'Số của bạn',
  nowServing: 'Đang gọi tới số',
  errors: {
    PHONE_NOT_VERIFIED: 'Bạn cần xác minh số điện thoại trước khi vào hàng.',
    ACCOUNT_BLOCKED: 'Tài khoản của bạn đang bị khoá.',
    BOT_CHECK_FAILED: 'Không qua được bước kiểm tra chống bot. Vui lòng thử lại.',
    BOT_CHECK_UNAVAILABLE: 'Không tải được bước xác minh. Kiểm tra mạng (hoặc tắt trình chặn quảng cáo cho trang này) rồi thử lại.',
    BOT_CHECK_PENDING: 'Bước xác minh chưa hoàn tất. Vui lòng thử lại.',
    BOT_CHECK_DOWN: 'Bước xác minh đang tạm thời gián đoạn. Vui lòng thử lại sau giây lát — bạn không mất chỗ trong hàng.',
    RATE_LIMITED: 'Bạn thao tác quá nhanh. Vui lòng thử lại sau ít phút.',
    WR_CLOSED: 'Hàng chờ đã đóng, không nhận thêm người mới.',
    WR_REVOKED: 'Quyền vào hàng của bạn đã bị thu hồi.',
  },
  genericError: 'Có lỗi xảy ra. Vui lòng thử lại.',
  rateLimited: (s) => `Bạn thao tác quá nhanh. Thử lại sau ${waitVi(s)}.`,
  overloaded: (s) => s ? `Hệ thống đang quá tải. Thử lại sau ${waitVi(s)} — bạn không mất chỗ trong hàng.` : 'Hệ thống đang quá tải. Vui lòng thử lại sau ít phút — bạn không mất chỗ trong hàng.',
  canRetry: 'Bạn có thể thử lại.',
  closeError: 'Đóng thông báo lỗi',
  botChecking: 'Đang xác minh bạn không phải bot…',
  botInteractive: 'Xác minh bạn không phải bot: hoàn tất ô kiểm tra bên dưới.',
  retryCheck: 'Thử lại',
};

export const EN: Strings = {
  lang: 'en',
  docTitle: 'Waiting room — DTicket',
  admittedTitle: "✅ It's your turn — DTicket",
  countdown: (t) => `${t} until the sale opens`,
  prequeueNote: 'Joining early gives no advantage — everyone who joins before opening is ordered at random',
  inPrequeue: "You're in the queue. When the sale opens you'll get your place.",
  join: 'Join the queue',
  rejoin: 'Join again',
  toEvent: 'Back to the event',
  leave: 'Leave the queue',
  leaveConfirm: 'Leave the queue? You lose your place and would start again at the back.',
  leaveYes: 'Leave',
  leaveNo: 'Stay',
  left: 'You left the queue.',
  requeued: 'Your time to buy ran out. Press "Join again" if you want to buy more.',
  opening: 'Assigning places…',
  joinPrompt: 'Join the queue to buy tickets.',
  position: (n) => `${n} people ahead of you`,
  eta: (lo, hi) => `about ${lo}–${hi} min`,
  etaUnderMinute: 'under 1 minute',
  etaLabel: 'Estimated wait',
  called: "It's your turn!",
  calledDetail: 'Taking you to checkout…',
  calledFull: 'Almost your turn',
  calledFullDetail: (n) => `Checkout is full${n ? ` (at most ${n} buyers at once)` : ''}. You go in as soon as someone finishes or their time runs out; please do not reload.`,
  calledAheadDetail: 'Someone with an earlier number is going in to checkout first. You are next and go in as soon as a place is free; please do not reload.',
  otherTab: 'Checkout is open in another tab',
  openHere: 'Open it in this tab',
  admitted: "It's your turn!",
  paused: 'Admissions paused',
  pausedDetail: 'The organiser has paused admissions. You keep your place.',
  pausedTechDetail: 'The queue is paused by a technical issue and will resume by itself. You keep your place.',
  draining: 'The queue is closed to new customers.',
  reconnecting: 'Reconnecting…',
  reconnectingDetail: "You won't lose your place. This page updates by itself.",
  revoked: 'Your access to this sale has been revoked.',
  expired: 'Your turn has expired.',
  expiredDetail: 'You can join the queue again.',
  usedUp: 'Your turn is over.',
  usedUpDetail: 'Join the queue again to buy more.',
  off: 'The waiting room is off.',
  gateOff: 'The waiting room has been switched off — you can buy now.',
  scheduled: (time) => `The queue is not open yet. Opens at ${time}.`,
  dontReload: "Don't reload — you won't lose your place.",
  soldOut: 'Sold out',
  low: 'Few left',
  progressLabel: 'Queue progress',
  almostTurn: 'Almost your turn!',
  room: 'Waiting room',
  yourNumber: 'Your number',
  nowServing: 'Now serving',
  errors: {
    PHONE_NOT_VERIFIED: 'Please verify your phone number before joining.',
    ACCOUNT_BLOCKED: 'Your account is blocked.',
    BOT_CHECK_FAILED: 'The bot check failed. Please try again.',
    BOT_CHECK_UNAVAILABLE: 'The verification step could not load. Check your network (or turn off your ad blocker for this page) and try again.',
    BOT_CHECK_PENDING: 'The verification step is not finished. Please try again.',
    BOT_CHECK_DOWN: 'The verification service is briefly unavailable. Please try again in a moment — you keep your place.',
    RATE_LIMITED: 'Too many attempts. Please try again in a few minutes.',
    WR_CLOSED: 'The queue is closed to new customers.',
    WR_REVOKED: 'Your access to this sale has been revoked.',
  },
  genericError: 'Something went wrong. Please try again.',
  rateLimited: (s) => `Too many attempts. Try again in ${waitEn(s)}.`,
  overloaded: (s) => s ? `We are overloaded right now. Try again in ${waitEn(s)} — you keep your place.` : 'We are overloaded right now. Please try again in a few minutes — you keep your place.',
  canRetry: 'You can try again now.',
  closeError: 'Dismiss error message',
  botChecking: "Checking you're human…",
  botInteractive: "Checking you're human: complete the check below.",
  retryCheck: 'Try again',
};

export function pickStrings(language: string | undefined | null): Strings {
  return language && /^en\b/i.test(language) ? EN : VI;
}
