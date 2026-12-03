// Build-time settings (Vite env, baked into the bundle; nothing secret).
// - VITE_TURNSTILE_SITE_KEY: the Cloudflare Turnstile site key of the checkout (07 §8.1). Unset (dev / test,
//   where the api runs CHECKOUT_TURNSTILE=off) → no widget, no token.
// - VITE_PAYMENT_METHODS: the methods offered, comma list of VNPAY | MOMO | MOCK, in that order of display
//   (the api's PAYMENT_METHODS; refused ones answer PAYMENT_METHOD_UNAVAILABLE). Default VNPAY,MOMO;
//   `pnpm pages:build` (local / compose images) sets MOCK.
// - VITE_PAYMENT_HOSTS: the gateway hosts the checkout may send the buyer to (https only), comma list. Default:
//   VNPay sandbox.vnpayment.vn and sandbox.vnpaytest.vn (test: the sandbox now sends buyers to the second) and
//   pay.vnpay.vn (production), MoMo test-payment.momo.vn (test) and
//   payment.momo.vn (production). The mock gateway's page is on this origin, always allowed. A payUrl elsewhere
//   is refused (no redirect, no new attempt): set this when a gateway moves its pay page.
const KNOWN = ['VNPAY', 'MOMO', 'MOCK'];

export function parseMethods(raw: string | undefined | null): string[] {
  const list = (raw ?? '').split(',').map((m) => m.trim().toUpperCase()).filter((m) => KNOWN.includes(m));
  return list.length ? [...new Set(list)] : ['VNPAY', 'MOMO'];
}

export const TURNSTILE_SITE_KEY: string | null = (import.meta.env.VITE_TURNSTILE_SITE_KEY as string | undefined)?.trim() || null;
export const PAYMENT_METHODS: string[] = parseMethods(import.meta.env.VITE_PAYMENT_METHODS as string | undefined);

export const DEFAULT_PAYMENT_HOSTS = ['sandbox.vnpayment.vn', 'sandbox.vnpaytest.vn', 'pay.vnpay.vn', 'test-payment.momo.vn', 'payment.momo.vn'];

export function parseHosts(raw: string | undefined | null): string[] {
  const list = (raw ?? '').split(',').map((h) => h.trim().toLowerCase()).filter((h) => /^[a-z0-9.-]+(:\d+)?$/.test(h));
  return list.length ? [...new Set(list)] : DEFAULT_PAYMENT_HOSTS;
}

export const PAYMENT_HOSTS: string[] = parseHosts(import.meta.env.VITE_PAYMENT_HOSTS as string | undefined);
