// UI strings. Vietnamese is the default; English when the buyer picks EN (lang.ts, the VI / EN switch).
import { ApiError } from './api.js';

type D = Record<string, unknown>;

export interface Strings {
  lang: 'vi' | 'en';
  nav: { events: string; login: string; signup: string; logout: string; account: string; signedInAs: (name: string) => string };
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
    signupTitle: string;
    signupLead: string;
    fullName: string;
    fullNameHint: string;
    phone: string;
    phoneHint: string;
    signupSend: string;
    phoneRequired: string;
    nameInvalid: string;
    toSignup: string;
    toLogin: string;
    profileTitle: string;
    profileLead: string;
    profileSave: string;
    saving: string;
    existingAccount: string;
    devCode: (code: string) => string;
    devFill: string;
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
    buyLogin: string;
    loginNote: string;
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
    left: (n: number) => string;
  };
  checkout: {
    title: string;
    loadingEvent: string;
    show: string;
    tickets: string;
    seats: string;
    seatMapLabel: string;
    seatLabel: (row: string, n: string) => string;
    seatsLost: (seats: string) => string;
    zones: string;
    zonesHint: string;
    zoneLabel: (name: string, price: string, state: string) => string;
    zonePickFirst: string;
    admissionLeft: string;
    admissionWarn: string;
    admissionLapsed: string;
    admissionSoldOut: string;
    less: (name: string) => string;
    more: (name: string) => string;
    left: (n: number) => string;
    soldOut: string;
    notOnSale: string;
    seatsChosen: (n: number) => string;
    seatLimit: (n: number) => string;
    orderLimit: (n: number) => string;
    legendFree: string;
    legendSel: string;
    legendOff: string;
    total: string;
    place: string;
    placing: string;
    pickFirst: string;
    noShows: string;
    eventSoldOut: string;
    creating: string;
    created: string;
    resumed: string;
    orderLabel: string;
    statusLabel: string;
    pending: string;
    holdLeft: string;
    summaryTitle: string;
    buyerTitle: string;
    buyerName: string;
    buyerContact: string;
    email: string;
    emailHint: string;
    emailInvalid: string;
    holdExpired: string;
    methods: string;
    methodLabel: Record<string, string>;
    pay: (total: string) => string;
    paying: string;
    cancel: string;
    cancelling: string;
    cancelled: string;
    pickAgain: string;
    failed: string;
    toQueue: string;
    retry: string;
    backToEvents: string;
    /** Leaving the checkout while admitted: the place goes to the next number (Task 10). */
    leave: string;
    leaveAsk: string;
    leaveStay: string;
    leaveGo: string;
  };
  result: {
    title: string;
    checking: string;
    paid: string;
    paidLead: string;
    paidEmail: (email: string) => string;
    paidView: string;
    pending: string;
    pendingLead: string;
    slow: string;
    slowLead: (orderId: string) => string;
    failed: string;
    failedLead: string;
    payAgain: string;
    expired: string;
    expiredLead: string;
    cancelled: string;
    cancelledLead: string;
    refunded: string;
    refundDone: string;
    refundPending: string;
    toEvent: string;
    noOrder: string;
    noAnswer: string;
    led: Record<'paid' | 'pending' | 'failed' | 'slow' | 'expired' | 'cancelled' | 'refunded', string>;
  };
  loading: string;
  errors: Record<string, (d: D, retryAfterS: number | null) => string>;
  network: string;
  /** A wait shown in an error ran out (the live countdown's last text). */
  canRetry: string;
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
  nav: { events: 'Sự kiện', login: 'Đăng nhập', signup: 'Đăng ký', logout: 'Đăng xuất', account: 'Tài khoản', signedInAs: (n) => `Đã đăng nhập: ${n}` },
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
    signupTitle: 'Tạo tài khoản',
    signupLead: 'Nhập họ tên và số điện thoại. Bạn sẽ nhận mã xác thực qua tin nhắn, không cần mật khẩu.',
    fullName: 'Họ và tên',
    fullNameHint: 'Tên in trên vé, ví dụ Nguyễn Văn An',
    phone: 'Số điện thoại',
    phoneHint: 'Số điện thoại Việt Nam, ví dụ 0912 345 678',
    signupSend: 'Tạo tài khoản',
    phoneRequired: 'Vui lòng nhập số điện thoại Việt Nam hợp lệ.',
    nameInvalid: 'Họ tên cần từ 2 đến 100 ký tự.',
    toSignup: 'Chưa có tài khoản? Đăng ký',
    toLogin: 'Đã có tài khoản? Đăng nhập',
    profileTitle: 'Hoàn tất tài khoản',
    profileLead: 'Cho chúng tôi biết họ tên của bạn để in trên vé.',
    profileSave: 'Lưu và tiếp tục',
    saving: 'Đang lưu…',
    existingAccount: 'Số điện thoại này đã có tài khoản, bạn đã được đăng nhập.',
    devCode: (c) => `Môi trường test: mã OTP của bạn là ${c}`,
    devFill: 'Điền mã',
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
    buyLogin: 'Đăng nhập để mua vé',
    loginNote: 'Bạn cần đăng nhập hoặc tạo tài khoản trước khi mua vé.',
    from: (p) => `Từ ${p}`,
    notOnSale: 'Chưa mở bán',
    opensAt: (w) => `Mở bán lúc ${w}`,
    soldOutAll: 'Hết vé',
    about: 'Giới thiệu',
    notFound: 'Không tìm thấy sự kiện',
    loadFailed: 'Không tải được sự kiện',
    notFoundLead: 'Sự kiện đã bị gỡ hoặc chưa được công bố.',
    seeOthers: 'Xem các sự kiện khác',
    queueNote: 'Khi đông người, bạn sẽ vào phòng chờ trước khi mua.',
    left: (n) => `Còn ${n} vé`,
  },
  checkout: {
    title: 'Chọn vé',
    loadingEvent: 'Đang tải sự kiện…',
    show: 'Suất diễn',
    tickets: 'Loại vé',
    seats: 'Chọn ghế',
    seatMapLabel: 'Sơ đồ ghế',
    seatLabel: (r, n) => `Hàng ${r} ghế ${n}`,
    seatsLost: (s) => `${s} vừa có người giữ nên đã được bỏ chọn. Vui lòng chọn ghế khác.`,
    zones: 'Chọn khu vực',
    zonesHint: 'Bấm vào khu vực trên sơ đồ để chọn vé, rồi chọn số lượng.',
    zoneLabel: (n, p, s) => `Khu ${n}, ${p}, ${s}`,
    zonePickFirst: 'Chọn một khu vực trên sơ đồ.',
    admissionLeft: 'Thời gian mua vé còn',
    admissionWarn: 'Còn chưa đầy 1 phút để đặt vé. Hết giờ bạn sẽ được đưa lại phòng chờ.',
    admissionLapsed: 'Hết thời gian mua vé. Đang đưa bạn lại phòng chờ…',
    admissionSoldOut: 'Hết thời gian mua vé, và sự kiện đã bán hết vé.',
    less: (n) => `Bớt 1 ${n}`,
    more: (n) => `Thêm 1 ${n}`,
    left: (n) => `Còn ${n} vé`,
    soldOut: 'Hết vé',
    notOnSale: 'Chưa mở bán',
    seatsChosen: (n) => n === 0 ? 'Chưa chọn ghế nào' : `Đã chọn ${n} ghế`,
    seatLimit: (n) => `Bạn chỉ có thể chọn tối đa ${n} ghế mỗi đơn`,
    orderLimit: (n) => `Mỗi đơn tối đa ${n} vé (gồm cả vé đứng và ghế).`,
    legendFree: 'Còn trống',
    legendSel: 'Đang chọn',
    legendOff: 'Đã bán / đang giữ',
    total: 'Tổng cộng',
    place: 'Đặt vé',
    placing: 'Đang giữ vé…',
    pickFirst: 'Hãy chọn ít nhất một vé.',
    noShows: 'Hiện không có suất nào đang mở bán.',
    eventSoldOut: 'Sự kiện đã hết vé.',
    creating: 'Đang tạo đơn…',
    created: 'Đã giữ vé',
    resumed: 'Bạn đang có một đơn chờ thanh toán cho suất này.',
    orderLabel: 'Mã đơn',
    statusLabel: 'Trạng thái',
    pending: 'CHỜ THANH TOÁN',
    holdLeft: 'Hoàn tất đặt vé trong',
    summaryTitle: 'Thông tin đặt vé',
    buyerTitle: 'Thông tin người mua',
    buyerName: 'Họ và tên',
    buyerContact: 'Liên hệ',
    email: 'Email nhận vé',
    emailHint: 'Chúng tôi gửi chi tiết vé tới email này sau khi thanh toán.',
    emailInvalid: 'Vui lòng nhập một địa chỉ email hợp lệ để nhận vé.',
    holdExpired: 'Đã hết thời gian giữ vé. Vui lòng chọn lại.',
    methods: 'Phương thức thanh toán',
    methodLabel: { VNPAY: 'VNPay (ATM, thẻ quốc tế, VNPay-QR)', MOMO: 'Ví MoMo', MOCK: 'Thanh toán thử (dev)' },
    pay: (p) => `Thanh toán ${p}`,
    paying: 'Đang chuyển tới cổng thanh toán…',
    cancel: 'Huỷ đơn',
    cancelling: 'Đang huỷ đơn…',
    cancelled: 'Đã huỷ đơn. Vé đã được trả lại.',
    pickAgain: 'Chọn lại vé',
    failed: 'Không đặt được vé',
    toQueue: 'Vào hàng chờ',
    retry: 'Thử lại',
    backToEvents: 'Về danh sách sự kiện',
    leave: 'Rời khỏi trang mua vé',
    leaveAsk: 'Rời trang mua vé? Bạn sẽ mất lượt mua và người tiếp theo trong hàng chờ sẽ được vào.',
    leaveStay: 'Ở lại',
    leaveGo: 'Rời trang',
  },
  result: {
    title: 'Kết quả thanh toán',
    checking: 'Đang kiểm tra kết quả thanh toán…',
    paid: 'Thanh toán thành công',
    paidLead: 'Cảm ơn bạn! Đơn hàng đã được thanh toán.',
    paidEmail: (e) => `Vé sẽ được gửi tới email ${e}.`,
    paidView: 'Bạn có thể xem vé trong đơn hàng.',
    pending: 'Đang chờ xác nhận thanh toán…',
    pendingLead: 'Vui lòng không đóng trang trong giây lát.',
    slow: 'Đang chờ cổng thanh toán xác nhận',
    slowLead: (id) => `Chúng tôi đang chờ xác nhận từ cổng thanh toán. Bạn sẽ nhận email khi có kết quả; không cần thanh toán lại. Mã đơn: ${id}.`,
    failed: 'Thanh toán không thành công',
    failedLead: 'Bạn chưa bị trừ tiền. Bạn có thể thử thanh toán lại khi đơn còn thời gian giữ vé.',
    payAgain: 'Thử thanh toán lại',
    expired: 'Đơn đã hết hạn giữ chỗ',
    expiredLead: 'Nếu bạn đã bị trừ tiền, hệ thống sẽ tự xử lý (giữ lại chỗ hoặc hoàn tiền) và thông báo qua email.',
    cancelled: 'Đơn hàng đã bị huỷ',
    cancelledLead: 'Vé của đơn này đã được trả lại.',
    refunded: 'Đã hoàn tiền',
    refundDone: 'Khoản thanh toán của bạn đã được hoàn tiền.',
    refundPending: 'Khoản thanh toán của bạn đang được hoàn tiền; bạn sẽ nhận email khi hoàn tất.',
    toEvent: 'Về trang sự kiện',
    noOrder: 'Thiếu mã đơn hàng.',
    noAnswer: 'Chưa kiểm tra được kết quả do mất kết nối. Nếu bạn đã thanh toán, bạn sẽ nhận email khi có kết quả; không cần thanh toán lại. Hãy tải lại trang sau ít phút.',
    led: { paid: 'ĐÃ THANH TOÁN', pending: 'CHỜ XÁC NHẬN', failed: 'THẤT BẠI', slow: 'CHỜ XÁC NHẬN', expired: 'HẾT HẠN', cancelled: 'ĐÃ HUỶ', refunded: 'ĐÃ HOÀN TIỀN' },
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
  canRetry: 'Bạn có thể thử lại.',
  generic: (ref) => `Đã có lỗi xảy ra. Mã tham chiếu: ${ref}.`,
};

export const EN: Strings = {
  lang: 'en',
  nav: { events: 'Events', login: 'Sign in', signup: 'Sign up', logout: 'Sign out', account: 'Account', signedInAs: (n) => `Signed in as ${n}` },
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
    signupTitle: 'Create an account',
    signupLead: 'Enter your name and phone number. We text you a code, no password needed.',
    fullName: 'Full name',
    fullNameHint: 'The name printed on your tickets',
    phone: 'Phone number',
    phoneHint: 'Vietnamese mobile number, e.g. 0912 345 678',
    signupSend: 'Create account',
    phoneRequired: 'Please enter a valid Vietnamese phone number.',
    nameInvalid: 'Your name must be 2 to 100 characters.',
    toSignup: 'No account yet? Sign up',
    toLogin: 'Already have an account? Sign in',
    profileTitle: 'Finish your account',
    profileLead: 'Tell us your name to print on your tickets.',
    profileSave: 'Save and continue',
    saving: 'Saving…',
    existingAccount: 'This phone number already has an account. You are signed in.',
    devCode: (c) => `Test environment: your code is ${c}`,
    devFill: 'Fill in code',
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
    buyLogin: 'Sign in to buy',
    loginNote: 'Sign in or create an account before buying tickets.',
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
    left: (n) => `${n} left`,
  },
  checkout: {
    title: 'Choose tickets',
    loadingEvent: 'Loading the event…',
    show: 'Show',
    tickets: 'Tickets',
    seats: 'Choose seats',
    seatMapLabel: 'Seat map',
    seatLabel: (r, n) => `Row ${r} seat ${n}`,
    seatsLost: (s) => `${s} was just taken by someone else and has been unselected. Please pick another seat.`,
    zones: 'Choose an area',
    zonesHint: 'Click an area on the map, then choose how many tickets.',
    zoneLabel: (n, p, s) => `Area ${n}, ${p}, ${s}`,
    zonePickFirst: 'Choose an area on the map.',
    admissionLeft: 'Time left to buy',
    admissionWarn: 'Less than a minute left to order. Then you go back to the waiting room.',
    admissionLapsed: 'Your time to buy is up. Taking you back to the waiting room…',
    admissionSoldOut: 'Your time to buy is up, and the event is sold out.',
    less: (n) => `One less ${n}`,
    more: (n) => `One more ${n}`,
    left: (n) => `${n} left`,
    soldOut: 'Sold out',
    notOnSale: 'Not on sale',
    seatsChosen: (n) => n === 0 ? 'No seats chosen' : `${n} seat${n === 1 ? '' : 's'} chosen`,
    seatLimit: (n) => `You can choose at most ${n} seats per order`,
    orderLimit: (n) => `At most ${n} tickets per order (standing and seats together).`,
    legendFree: 'Available',
    legendSel: 'Chosen',
    legendOff: 'Sold / held',
    total: 'Total',
    place: 'Book',
    placing: 'Holding your tickets…',
    pickFirst: 'Choose at least one ticket.',
    noShows: 'No show is on sale right now.',
    eventSoldOut: 'This event is sold out.',
    creating: 'Creating your order…',
    created: 'Tickets held',
    resumed: 'You already have an order awaiting payment for this show.',
    orderLabel: 'Order',
    statusLabel: 'Status',
    pending: 'AWAITING PAYMENT',
    holdLeft: 'Complete your order within',
    summaryTitle: 'Your order',
    buyerTitle: 'Buyer',
    buyerName: 'Full name',
    buyerContact: 'Contact',
    email: 'Email for your tickets',
    emailHint: 'We send your ticket details to this email after payment.',
    emailInvalid: 'Please enter a valid email address for your tickets.',
    holdExpired: 'Your hold has expired. Please choose again.',
    methods: 'Payment method',
    methodLabel: { VNPAY: 'VNPay (ATM, cards, VNPay-QR)', MOMO: 'MoMo wallet', MOCK: 'Test payment (dev)' },
    pay: (p) => `Pay ${p}`,
    paying: 'Redirecting to the payment gateway…',
    cancel: 'Cancel order',
    cancelling: 'Cancelling…',
    cancelled: 'Order cancelled. The tickets were released.',
    pickAgain: 'Choose again',
    failed: 'Could not book',
    toQueue: 'Go to the waiting room',
    retry: 'Try again',
    backToEvents: 'Back to events',
    leave: 'Leave the ticket page',
    leaveAsk: 'Leave the ticket page? You will lose your turn and the next person in the queue will get in.',
    leaveStay: 'Stay',
    leaveGo: 'Leave',
  },
  result: {
    title: 'Payment result',
    checking: 'Checking your payment…',
    paid: 'Payment successful',
    paidLead: 'Thank you! Your order is paid.',
    paidEmail: (e) => `Your tickets will be sent to ${e}.`,
    paidView: 'You can see your tickets in your order.',
    pending: 'Waiting for the payment confirmation…',
    pendingLead: 'Please keep this page open for a moment.',
    slow: 'Waiting for the payment gateway',
    slowLead: (id) => `We are waiting for the gateway to confirm. You will get an email with the result; do not pay again. Order: ${id}.`,
    failed: 'Payment failed',
    failedLead: 'You were not charged. You can pay again while your tickets are held.',
    payAgain: 'Pay again',
    expired: 'Your hold has expired',
    expiredLead: 'If you were charged, we will sort it out automatically (re-hold or refund) and email you.',
    cancelled: 'Order cancelled',
    cancelledLead: 'The tickets of this order were released.',
    refunded: 'Refunded',
    refundDone: 'Your payment has been refunded.',
    refundPending: 'Your payment is being refunded; you will get an email when it is done.',
    toEvent: 'Back to the event',
    noOrder: 'The order id is missing.',
    noAnswer: 'We could not check the result: the connection is down. If you paid, you will get an email with the result; do not pay again. Reload this page in a few minutes.',
    led: { paid: 'PAID', pending: 'CONFIRMING', failed: 'FAILED', slow: 'CONFIRMING', expired: 'EXPIRED', cancelled: 'CANCELLED', refunded: 'REFUNDED' },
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
  canRetry: 'You can try again now.',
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
