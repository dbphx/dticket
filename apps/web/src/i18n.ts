// UI strings. Vietnamese is the default; English when the buyer picks EN (lang.ts, the VI / EN switch).
import { ApiError } from './api.js';

type D = Record<string, unknown>;

export interface Strings {
  lang: 'vi' | 'en';
  nav: { events: string; login: string; signup: string; logout: string; account: string; myTickets: string; manageTickets: string; finishAccount: string; signedInAs: (name: string) => string; accountMenu: (name: string) => string };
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
    phone: string;
    phoneHint: string;
    signupSend: string;
    phoneRequired: string;
    toSignup: string;
    toLogin: string;
    existingAccount: string;
    devCode: (code: string) => string;
    devFill: string;
    tabsLabel: string;
    tabUsername: string;
    tabPhone: string;
    username: string;
    password: string;
    showPassword: string;
    hidePassword: string;
    signIn: string;
    signingIn: string;
    forgot: string;
    resetNote: string;
    credentialsRequired: string;
  };
  account: AccountStrings;
  events: {
    title: string;
    lead: string;
    empty: string;
    from: (price: string) => string;
    onSale: string;
    hotTitle: string;
    hotLead: string;
    upcomingTitle: string;
    upcomingLead: string;
    allTitle: string;
    badge: { low: string; new: string; soon: string; notOnSale: string; soldOut: string };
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
    lapsed: string;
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
    buyerUsername: string;
    buyerPhone: string;
    buyerEmail: string;
    editProfile: string;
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
    /** Leaving while an order of the page still holds tickets (GO-API-143): give them back now? */
    holdTitle: string;
    /** `left`: the hold's time left (mm:ss), null when unknown. */
    holdAsk: (left: string | null) => string;
    holdRelease: string;
    holdKeep: string;
    holdStay: string;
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
    toTickets: string;
  };
  /** "Vé của tôi" (/tickets, tickets-page.ts). */
  tickets: {
    title: string;
    tabsLabel: string;
    upcoming: string;
    past: string;
    hint: string;
    zoom: string;
    close: string;
    voided: string;
    checkedIn: (hhmm: string) => string;
    updatedAt: (hhmm: string) => string;
    emptyUpcoming: string;
    emptyPast: string;
    loadFailed: string;
    codeLabel: string;
    seat: (label: string) => string;
    zone: (code: string) => string;
    freeSeating: string;
    qrLabel: (code: string) => string;
    /** /me/tickets: the page with the three tabs (GO-API-144). */
    manageTitle: string;
    orders: string;
    filtered: (title: string) => string;
    showAll: string;
    notFound: string;
  };
  /** "Đơn hàng" tab of "Quản lý vé" (orders-panel.ts). */
  orders: {
    listLabel: string;
    status: Record<string, string>;
    holdLeft: (mmss: string) => string;
    code: (code: string) => string;
    qty: (n: number) => string;
    placedAt: (when: string) => string;
    refunded: (amount: string) => string;
    resume: string;
    cancel: string;
    viewTickets: string;
    details: string;
    hideDetails: string;
    more: string;
    empty: string;
    loadFailed: string;
    detailFailed: string;
    retry: string;
    confirmTitle: string;
    confirmBody: (code: string) => string;
    confirmYes: string;
    confirmNo: string;
    cancelled: string;
    items: string;
    payments: string;
    noPayments: string;
    refunds: string;
    total: string;
    paymentStatus: Record<string, string>;
    refundStatus: Record<string, string>;
    /** payment_attempt.method as the buyer knows it. */
    method: Record<string, string>;
  };
  loading: string;
  errors: Record<string, (d: D, retryAfterS: number | null) => string>;
  network: string;
  /** A wait shown in an error ran out (the live countdown's last text). */
  canRetry: string;
  /** The close button of the error bar (error-visible.ts): its accessible name. */
  closeError: string;
  /** A failure no code caught and that has no reference code to quote (error-visible.ts catchUnexpected). */
  unexpected: string;
  generic: (ref: string) => string;
  /** A 5xx without a known code: a temporary fault, with the reference for support. */
  serverError: (ref: string) => string;
}

export type AccountProblem =
  | 'usernameRule' | 'usernameTaken' | 'passwordRequired' | 'passwordLength' | 'passwordWeak' | 'passwordIdentity'
  | 'passwordChars' | 'confirmMismatch' | 'nameInvalid' | 'emailInvalid' | 'dobInvalid' | 'dobAge' | 'genderInvalid'
  | 'currentRequired' | 'currentWrong' | 'invalid';

export interface AccountStrings {
  pageTitle: string;
  formTitle: string;
  formLead: string;
  setupTitle: string;
  setupLead: string;
  username: string;
  usernameHint: string;
  password: string;
  passwordHint: string;
  confirm: string;
  fullName: string;
  fullNameHint: string;
  email: string;
  emailHint: string;
  dob: string;
  gender: string;
  genders: Record<'' | 'male' | 'female' | 'other' | 'undisclosed', string>;
  save: string;
  saving: string;
  later: string;
  back: string;
  fixFields: string;
  alreadySet: string;
  problems: Record<AccountProblem, string>;
  personalTitle: string;
  phone: string;
  saveProfile: string;
  profileSaved: string;
  passwordTitle: string;
  current: string;
  currentOptional: string;
  newPassword: string;
  confirmNew: string;
  changePassword: string;
  passwordChanged: string;
  resetNote: string;
  loadFailed: string;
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

/** SERVICE_UNAVAILABLE's wait: details.retryAfter or Retry-After; null when the server named none. */
const overloadWait = (d: D, r: number | null): number | null => {
  const v = typeof d.retryAfter === 'number' ? d.retryAfter : r;
  return v && v > 0 ? Math.ceil(v) : null;
};

/**
 * 409 ADMISSION_USED (backend orders/create.go, payments/apply.go): this admission already has an order (one
 * admission, one order). Same words as the checkout's own message (checkout-codes.ts), for pages other than checkout.
 */
const admissionUsedVi = () => 'Lượt vào này đã có một đơn hàng. Xem đơn trong mục Vé của tôi; muốn mua thêm, hãy vào lại hàng chờ.';
const admissionUsedEn = () => 'This turn in the queue already has an order. See it in My tickets; to buy more, join the queue again.';

const queueVi = () => 'Sự kiện đang đông, bạn cần vào hàng chờ.';
const queueEn = () => 'This event is busy: please go through the waiting room.';

export const VI: Strings = {
  lang: 'vi',
  nav: { events: 'Sự kiện', login: 'Đăng nhập', signup: 'Đăng ký', logout: 'Đăng xuất', account: 'Tài khoản', myTickets: 'Vé của tôi', manageTickets: 'Quản lý vé', finishAccount: 'Hoàn tất tài khoản', signedInAs: (n) => `Đã đăng nhập: ${n}`, accountMenu: (n) => `Tài khoản: ${n}` },
  login: {
    title: 'Đăng nhập',
    lead: 'Đăng nhập bằng tên đăng nhập và mật khẩu, hoặc bằng mã gửi tới số điện thoại.',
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
    signupLead: 'Nhập số điện thoại để nhận mã xác thực qua tin nhắn, rồi đặt tên đăng nhập và mật khẩu.',
    phone: 'Số điện thoại',
    phoneHint: 'Số điện thoại Việt Nam, ví dụ 0912 345 678',
    signupSend: 'Tạo tài khoản',
    phoneRequired: 'Vui lòng nhập số điện thoại Việt Nam hợp lệ.',
    toSignup: 'Chưa có tài khoản? Đăng ký',
    toLogin: 'Đã có tài khoản? Đăng nhập',
    existingAccount: 'Số điện thoại này đã có tài khoản — bạn đã được đăng nhập.',
    devCode: (c) => `Môi trường test: mã OTP của bạn là ${c}`,
    devFill: 'Điền mã',
    tabsLabel: 'Cách đăng nhập',
    tabUsername: 'Tên đăng nhập',
    tabPhone: 'Số điện thoại',
    username: 'Tên đăng nhập',
    password: 'Mật khẩu',
    showPassword: 'Hiện mật khẩu',
    hidePassword: 'Ẩn mật khẩu',
    signIn: 'Đăng nhập',
    signingIn: 'Đang đăng nhập…',
    forgot: 'Quên mật khẩu? Đăng nhập bằng số điện thoại',
    resetNote: 'Đăng nhập bằng mã gửi tới số điện thoại của bạn, rồi đặt mật khẩu mới.',
    credentialsRequired: 'Vui lòng nhập tên đăng nhập và mật khẩu.',
  },
  account: {
    pageTitle: 'Tài khoản',
    formTitle: 'Thông tin tài khoản',
    formLead: 'Đặt tên đăng nhập và mật khẩu cho lần sau, và cho chúng tôi biết họ tên in trên vé.',
    setupTitle: 'Hoàn tất tài khoản',
    setupLead: 'Tài khoản của bạn chưa có tên đăng nhập và mật khẩu. Điền một lần, lần sau bạn có thể đăng nhập bằng tên đăng nhập.',
    username: 'Tên đăng nhập',
    usernameHint: 'Từ 3 đến 30 ký tự: chữ thường không dấu, số, dấu chấm hoặc gạch dưới, bắt đầu bằng chữ. Không đổi được sau này.',
    password: 'Mật khẩu',
    passwordHint: 'Từ 8 đến 72 ký tự, có ít nhất một chữ cái và một chữ số.',
    confirm: 'Nhập lại mật khẩu',
    fullName: 'Họ và tên',
    fullNameHint: 'Tên in trên vé, ví dụ Nguyễn Văn An',
    email: 'Email (không bắt buộc)',
    emailHint: 'Để nhận vé và thông báo về đơn hàng.',
    dob: 'Ngày sinh (không bắt buộc)',
    gender: 'Giới tính (không bắt buộc)',
    genders: { '': 'Không chọn', male: 'Nam', female: 'Nữ', other: 'Khác', undisclosed: 'Không muốn nói' },
    save: 'Lưu và tiếp tục',
    saving: 'Đang lưu…',
    later: 'Để sau',
    back: 'Quay lại',
    fixFields: 'Vui lòng kiểm tra các ô được đánh dấu.',
    alreadySet: 'Tài khoản này đã được hoàn tất trước đó.',
    problems: {
      usernameRule: 'Tên đăng nhập cần 3–30 ký tự: bắt đầu bằng chữ cái, sau đó là chữ thường không dấu, số, dấu chấm hoặc gạch dưới.',
      usernameTaken: 'Tên đăng nhập này đã có người dùng. Hãy chọn tên khác.',
      passwordRequired: 'Vui lòng nhập mật khẩu.',
      passwordLength: 'Mật khẩu cần từ 8 đến 72 ký tự.',
      passwordWeak: 'Mật khẩu cần có ít nhất một chữ cái và một chữ số.',
      passwordIdentity: 'Mật khẩu không được trùng tên đăng nhập hoặc số điện thoại.',
      passwordChars: 'Mật khẩu có ký tự không hợp lệ.',
      confirmMismatch: 'Mật khẩu nhập lại không khớp.',
      nameInvalid: 'Họ tên cần từ 2 đến 100 ký tự.',
      emailInvalid: 'Email không hợp lệ.',
      dobInvalid: 'Ngày sinh không hợp lệ.',
      dobAge: 'Tuổi cần từ 13 đến 120.',
      genderInvalid: 'Giới tính không hợp lệ.',
      currentRequired: 'Vui lòng nhập mật khẩu hiện tại.',
      currentWrong: 'Mật khẩu hiện tại không đúng.',
      invalid: 'Giá trị không hợp lệ.',
    },
    personalTitle: 'Thông tin cá nhân',
    phone: 'Số điện thoại',
    saveProfile: 'Lưu thay đổi',
    profileSaved: 'Đã lưu thông tin.',
    passwordTitle: 'Mật khẩu',
    current: 'Mật khẩu hiện tại',
    currentOptional: 'Mật khẩu hiện tại (không bắt buộc)',
    newPassword: 'Mật khẩu mới',
    confirmNew: 'Nhập lại mật khẩu mới',
    changePassword: 'Đổi mật khẩu',
    passwordChanged: 'Đã đổi mật khẩu. Các thiết bị khác đã được đăng xuất.',
    resetNote: 'Đặt mật khẩu mới (không cần mật khẩu cũ trong 15 phút)',
    loadFailed: 'Không tải được thông tin tài khoản.',
  },
  events: {
    title: 'Sự kiện đang mở bán',
    lead: 'Chọn sự kiện để xem suất diễn và loại vé.',
    empty: 'Hiện chưa có sự kiện nào đang mở bán.',
    from: (p) => `Từ ${p}`,
    onSale: 'Đang bán',
    hotTitle: 'Sự kiện hot',
    hotLead: 'Đang mở bán, nhiều người quan tâm',
    upcomingTitle: 'Sắp diễn ra',
    upcomingLead: 'Trong 30 ngày tới',
    allTitle: 'Tất cả sự kiện đang mở bán',
    badge: { low: 'Sắp hết vé', new: 'Mới mở bán', soon: 'Sắp diễn ra', notOnSale: 'Sắp mở bán', soldOut: 'Hết vé' },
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
    lapsed: 'Hết thời gian mua vé. Bấm "Mua vé" để xếp hàng lại.',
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
    admissionLapsed: 'Hết thời gian mua vé. Đang đưa bạn về trang sự kiện…',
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
    buyerUsername: 'Tên đăng nhập',
    buyerPhone: 'Số điện thoại',
    buyerEmail: 'Email nhận vé',
    editProfile: 'Sửa thông tin',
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
    holdTitle: 'Huỷ giữ vé?',
    holdAsk: (left) => `Vé bạn đang giữ sẽ được trả lại ngay để người khác mua.${left ? ` Vé còn được giữ cho bạn ${left}.` : ''}`,
    holdRelease: 'Huỷ giữ vé và rời trang',
    holdKeep: 'Giữ vé, rời trang',
    holdStay: 'Ở lại',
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
    toTickets: 'Xem vé',
  },
  tickets: {
    title: 'Vé của tôi',
    tabsLabel: 'Suất diễn',
    upcoming: 'Vé sắp tới',
    past: 'Đã qua',
    hint: 'Tăng độ sáng màn hình khi quét vé',
    zoom: 'Phóng to QR',
    close: 'Đóng',
    voided: 'Vé đã huỷ',
    checkedIn: (t) => `Đã vào cổng lúc ${t}`,
    updatedAt: (t) => `Cập nhật lúc ${t}`,
    emptyUpcoming: 'Bạn chưa có vé cho suất diễn sắp tới.',
    emptyPast: 'Chưa có suất diễn nào đã qua.',
    loadFailed: 'Chưa tải được vé. Kiểm tra kết nối rồi tải lại trang.',
    codeLabel: 'Mã vé',
    seat: (l) => `Ghế ${l}`,
    zone: (z) => `Khu ${z}`,
    freeSeating: 'Tự do',
    qrLabel: (c) => `Mã QR của vé ${c}`,
    manageTitle: 'Quản lý vé',
    orders: 'Đơn hàng',
    filtered: (t) => `Đang xem vé của: ${t}`,
    showAll: 'Xem tất cả vé',
    notFound: 'Chưa thấy vé của đơn này. Vé có thể đang được xuất, hãy tải lại sau ít phút.',
  },
  orders: {
    listLabel: 'Đơn hàng của bạn',
    status: {
      PENDING_PAYMENT: 'Chờ thanh toán', PAID: 'Đã thanh toán', FULFILLED: 'Đã thanh toán', EXPIRED: 'Hết hạn',
      CANCELLED: 'Đã huỷ', REFUNDED: 'Đã hoàn tiền', PARTIALLY_REFUNDED: 'Hoàn tiền một phần',
    },
    holdLeft: (t) => `Giữ vé còn ${t}`,
    code: (c) => `Mã đơn ${c}`,
    qty: (n) => `${n} vé`,
    placedAt: (w) => `Đặt lúc ${w}`,
    refunded: (a) => `Đã hoàn ${a}`,
    resume: 'Thanh toán tiếp',
    cancel: 'Huỷ đơn',
    viewTickets: 'Xem vé',
    details: 'Chi tiết',
    hideDetails: 'Ẩn chi tiết',
    more: 'Xem thêm',
    empty: 'Bạn chưa có đơn hàng nào.',
    loadFailed: 'Chưa tải được đơn hàng.',
    detailFailed: 'Chưa tải được chi tiết đơn.',
    retry: 'Thử lại',
    confirmTitle: 'Huỷ đơn này?',
    confirmBody: (c) => `Đơn ${c} sẽ bị huỷ và vé đang giữ được trả lại. Bạn không thể hoàn tác.`,
    confirmYes: 'Huỷ đơn',
    confirmNo: 'Không, giữ đơn',
    cancelled: 'Đã huỷ đơn.',
    items: 'Vé trong đơn',
    payments: 'Thanh toán',
    noPayments: 'Chưa có lần thanh toán nào.',
    refunds: 'Hoàn tiền',
    total: 'Tổng cộng',
    paymentStatus: {
      CREATED: 'Mới tạo', PENDING: 'Đang chờ', AWAITING_RESULT: 'Đang chờ kết quả', SUCCEEDED: 'Thành công', FAILED: 'Thất bại',
      EXPIRED: 'Hết hạn', AMOUNT_MISMATCH: 'Sai số tiền',
    },
    refundStatus: {
      REQUESTED: 'Đã yêu cầu', APPROVED: 'Đã duyệt', PROCESSING: 'Đang xử lý', SUCCEEDED: 'Đã hoàn', FAILED: 'Hoàn thất bại',
      MANUAL_REQUIRED: 'Đang xử lý thủ công', REJECTED: 'Bị từ chối',
    },
    method: { VNPAY: 'VNPay', MOMO: 'Ví MoMo', ZALOPAY: 'ZaloPay', MOCK: 'Thanh toán thử', FREE: 'Miễn phí', OFFLINE: 'Tại quầy' },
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
    INVALID_CREDENTIALS: () => 'Tên đăng nhập hoặc mật khẩu không đúng.',
    USERNAME_TAKEN: () => 'Tên đăng nhập này đã có người dùng. Hãy chọn tên khác.',
    ACCOUNT_ALREADY_SET: () => 'Tài khoản này đã được hoàn tất trước đó.',
    SERVICE_UNAVAILABLE: (d, r) => {
      const w = overloadWait(d, r);
      return w ? `Hệ thống đang quá tải. Thử lại sau ${waitVi(w)}.` : 'Hệ thống đang quá tải. Vui lòng thử lại sau ít phút.';
    },
    ADMISSION_USED: admissionUsedVi,
  },
  network: 'Mất kết nối. Kiểm tra mạng rồi thử lại.',
  canRetry: 'Bạn có thể thử lại.',
  closeError: 'Đóng thông báo lỗi',
  unexpected: 'Đã có lỗi xảy ra. Vui lòng thử lại.',
  generic: (ref) => `Đã có lỗi xảy ra. Vui lòng thử lại; nếu vẫn lỗi, hãy liên hệ hỗ trợ kèm mã tham chiếu ${ref}.`,
  serverError: (ref) => `Hệ thống đang gặp sự cố tạm thời. Vui lòng thử lại sau ít phút (mã tham chiếu ${ref}).`,
};

export const EN: Strings = {
  lang: 'en',
  nav: { events: 'Events', login: 'Sign in', signup: 'Sign up', logout: 'Sign out', account: 'Account', myTickets: 'My tickets', manageTickets: 'Manage tickets', finishAccount: 'Finish your account', signedInAs: (n) => `Signed in as ${n}`, accountMenu: (n) => `Account: ${n}` },
  login: {
    title: 'Sign in',
    lead: 'Sign in with your username and password, or with a code sent to your phone.',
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
    signupLead: 'Enter your phone number to get a code by text message, then choose a username and password.',
    phone: 'Phone number',
    phoneHint: 'Vietnamese mobile number, e.g. 0912 345 678',
    signupSend: 'Create account',
    phoneRequired: 'Please enter a valid Vietnamese phone number.',
    toSignup: 'No account yet? Sign up',
    toLogin: 'Already have an account? Sign in',
    existingAccount: 'This phone number already has an account. You are signed in.',
    devCode: (c) => `Test environment: your code is ${c}`,
    devFill: 'Fill in code',
    tabsLabel: 'How to sign in',
    tabUsername: 'Username',
    tabPhone: 'Phone number',
    username: 'Username',
    password: 'Password',
    showPassword: 'Show password',
    hidePassword: 'Hide password',
    signIn: 'Sign in',
    signingIn: 'Signing in…',
    forgot: 'Forgot your password? Sign in with your phone',
    resetNote: 'Sign in with a code sent to your phone, then set a new password.',
    credentialsRequired: 'Please enter your username and password.',
  },
  account: {
    pageTitle: 'Account',
    formTitle: 'Account details',
    formLead: 'Choose a username and password for next time, and tell us the name to print on your tickets.',
    setupTitle: 'Finish your account',
    setupLead: 'Your account has no username and password yet. Fill this in once; next time you can sign in with your username.',
    username: 'Username',
    usernameHint: '3 to 30 characters: lower-case letters, digits, dots or underscores, starting with a letter. It cannot be changed later.',
    password: 'Password',
    passwordHint: '8 to 72 characters, with at least one letter and one digit.',
    confirm: 'Repeat the password',
    fullName: 'Full name',
    fullNameHint: 'The name printed on your tickets',
    email: 'Email (optional)',
    emailHint: 'For your tickets and order updates.',
    dob: 'Date of birth (optional)',
    gender: 'Gender (optional)',
    genders: { '': 'Not set', male: 'Male', female: 'Female', other: 'Other', undisclosed: 'Prefer not to say' },
    save: 'Save and continue',
    saving: 'Saving…',
    later: 'Later',
    back: 'Back',
    fixFields: 'Please check the highlighted fields.',
    alreadySet: 'This account was already completed.',
    problems: {
      usernameRule: 'Usernames are 3–30 characters: a letter first, then lower-case letters, digits, dots or underscores.',
      usernameTaken: 'This username is taken. Please choose another.',
      passwordRequired: 'Please enter a password.',
      passwordLength: 'Passwords are 8 to 72 characters.',
      passwordWeak: 'Use at least one letter and one digit.',
      passwordIdentity: 'The password must not be your username or phone number.',
      passwordChars: 'The password contains characters that are not allowed.',
      confirmMismatch: 'The passwords do not match.',
      nameInvalid: 'Your name must be 2 to 100 characters.',
      emailInvalid: 'Invalid email address.',
      dobInvalid: 'Invalid date of birth.',
      dobAge: 'Your age must be between 13 and 120.',
      genderInvalid: 'Invalid gender.',
      currentRequired: 'Please enter your current password.',
      currentWrong: 'The current password is wrong.',
      invalid: 'Invalid value.',
    },
    personalTitle: 'Personal details',
    phone: 'Phone number',
    saveProfile: 'Save changes',
    profileSaved: 'Saved.',
    passwordTitle: 'Password',
    current: 'Current password',
    currentOptional: 'Current password (optional)',
    newPassword: 'New password',
    confirmNew: 'Repeat the new password',
    changePassword: 'Change password',
    passwordChanged: 'Password changed. Your other devices were signed out.',
    resetNote: 'Set a new password (no old password needed for 15 minutes)',
    loadFailed: 'Could not load your account.',
  },
  events: {
    title: 'Events on sale',
    lead: 'Pick an event to see its shows and tickets.',
    empty: 'No events are on sale right now.',
    from: (p) => `From ${p}`,
    onSale: 'On sale',
    hotTitle: 'Hot right now',
    hotLead: 'On sale and in demand',
    upcomingTitle: 'Coming up',
    upcomingLead: 'In the next 30 days',
    allTitle: 'All events on sale',
    badge: { low: 'Few left', new: 'Just opened', soon: 'Coming up', notOnSale: 'Sale soon', soldOut: 'Sold out' },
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
    lapsed: 'Your time to buy ran out. Press "Buy tickets" to queue again.',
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
    admissionLapsed: 'Your time to buy is up. Taking you back to the event page…',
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
    buyerUsername: 'Username',
    buyerPhone: 'Phone',
    buyerEmail: 'Ticket e-mail',
    editProfile: 'Edit details',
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
    holdTitle: 'Release your tickets?',
    holdAsk: (left) => `The tickets you are holding will be released right away for others to buy.${left ? ` They are held for you for another ${left}.` : ''}`,
    holdRelease: 'Release tickets and leave',
    holdKeep: 'Keep tickets, leave',
    holdStay: 'Stay',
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
    toTickets: 'View tickets',
  },
  tickets: {
    title: 'My tickets',
    tabsLabel: 'Shows',
    upcoming: 'Upcoming',
    past: 'Past',
    hint: 'Turn up the screen brightness when your ticket is scanned',
    zoom: 'Enlarge QR',
    close: 'Close',
    voided: 'Ticket cancelled',
    checkedIn: (t) => `Checked in at ${t}`,
    updatedAt: (t) => `Updated at ${t}`,
    emptyUpcoming: 'You have no tickets for upcoming shows.',
    emptyPast: 'No past shows yet.',
    loadFailed: 'Could not load your tickets. Check your connection and reload the page.',
    codeLabel: 'Ticket code',
    seat: (l) => `Seat ${l}`,
    zone: (z) => `Zone ${z}`,
    freeSeating: 'Free seating',
    qrLabel: (c) => `QR code of ticket ${c}`,
    manageTitle: 'Manage tickets',
    orders: 'Orders',
    filtered: (t) => `Showing tickets for: ${t}`,
    showAll: 'Show all tickets',
    notFound: 'No tickets for this order yet. They may still be on their way: reload in a few minutes.',
  },
  orders: {
    listLabel: 'Your orders',
    status: {
      PENDING_PAYMENT: 'Awaiting payment', PAID: 'Paid', FULFILLED: 'Paid', EXPIRED: 'Expired',
      CANCELLED: 'Cancelled', REFUNDED: 'Refunded', PARTIALLY_REFUNDED: 'Partly refunded',
    },
    holdLeft: (t) => `Held for ${t}`,
    code: (c) => `Order ${c}`,
    qty: (n) => `${n} ticket${n === 1 ? '' : 's'}`,
    placedAt: (w) => `Placed ${w}`,
    refunded: (a) => `Refunded ${a}`,
    resume: 'Continue payment',
    cancel: 'Cancel order',
    viewTickets: 'View tickets',
    details: 'Details',
    hideDetails: 'Hide details',
    more: 'Show more',
    empty: 'You have no orders yet.',
    loadFailed: 'Could not load your orders.',
    detailFailed: 'Could not load the order details.',
    retry: 'Try again',
    confirmTitle: 'Cancel this order?',
    confirmBody: (c) => `Order ${c} will be cancelled and its held tickets released. This cannot be undone.`,
    confirmYes: 'Cancel order',
    confirmNo: 'No, keep it',
    cancelled: 'Order cancelled.',
    items: 'Tickets in this order',
    payments: 'Payment',
    noPayments: 'No payment attempts yet.',
    refunds: 'Refunds',
    total: 'Total',
    paymentStatus: {
      CREATED: 'Created', PENDING: 'Pending', AWAITING_RESULT: 'Awaiting result', SUCCEEDED: 'Succeeded', FAILED: 'Failed',
      EXPIRED: 'Expired', AMOUNT_MISMATCH: 'Amount mismatch',
    },
    refundStatus: {
      REQUESTED: 'Requested', APPROVED: 'Approved', PROCESSING: 'Processing', SUCCEEDED: 'Refunded', FAILED: 'Failed',
      MANUAL_REQUIRED: 'Handled manually', REJECTED: 'Rejected',
    },
    method: { VNPAY: 'VNPay', MOMO: 'MoMo wallet', ZALOPAY: 'ZaloPay', MOCK: 'Test payment', FREE: 'Free', OFFLINE: 'At the counter' },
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
    INVALID_CREDENTIALS: () => 'Wrong username or password.',
    USERNAME_TAKEN: () => 'This username is taken. Please choose another.',
    ACCOUNT_ALREADY_SET: () => 'This account was already completed.',
    SERVICE_UNAVAILABLE: (d, r) => {
      const w = overloadWait(d, r);
      return w ? `We are overloaded right now. Try again in ${waitEn(w)}.` : 'We are overloaded right now. Please try again in a few minutes.';
    },
    ADMISSION_USED: admissionUsedEn,
  },
  network: 'Connection lost. Check your network and try again.',
  canRetry: 'You can try again now.',
  closeError: 'Dismiss error message',
  unexpected: 'Something went wrong. Please try again.',
  generic: (ref) => `Something went wrong. Please try again; if it keeps failing, contact support with reference ${ref}.`,
  serverError: (ref) => `We are having a temporary problem. Please try again in a few minutes (reference ${ref}).`,
};

export function pickStrings(language: string | undefined | null): Strings {
  return language && /^en\b/i.test(language) ? EN : VI;
}

/**
 * The code the messages know an error by: its own, or, for an answer without a JSON error body (an edge or
 * proxy page: `HTTP_<status>`), the one its status means (429 → RATE_LIMITED, 503 → SERVICE_UNAVAILABLE).
 */
export function canonicalCode(e: ApiError): string {
  if (e.code === `HTTP_${e.status}`) {
    if (e.status === 429) return 'RATE_LIMITED';
    if (e.status === 503) return 'SERVICE_UNAVAILABLE';
  }
  return e.code;
}

/** Spec 04 §3.3: code → message; unknown → a plain message with the code as reference (never the code alone). */
/** The message for a failure nobody caught: the api's own wording when it is an api error (it has a code), else a
 *  plain one; never a reference code that does not exist ("UNKNOWN"). */
export function unexpectedMessage(t: Strings, e: unknown): string {
  return e instanceof ApiError ? errorMessage(t, e) : t.unexpected;
}

export function errorMessage(t: Strings, e: unknown): string {
  if (!(e instanceof ApiError)) return t.generic('UNKNOWN');
  if (e.code === 'NETWORK') return t.network;
  const f = t.errors[canonicalCode(e)];
  if (f) return f(e.details, e.retryAfterS);
  if (e.status === 429) return t.errors.RATE_LIMITED!(e.details, e.retryAfterS);
  if (e.status === 503) return t.errors.SERVICE_UNAVAILABLE!(e.details, e.retryAfterS);
  return e.status >= 500 ? t.serverError(e.code) : t.generic(e.code);
}
