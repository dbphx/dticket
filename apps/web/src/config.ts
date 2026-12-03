// Build-time settings (Vite env, baked into the bundle; nothing secret).
// - VITE_TURNSTILE_SITE_KEY: the Cloudflare Turnstile site key of the checkout (07 §8.1). Unset (dev / test,
//   where the api runs CHECKOUT_TURNSTILE=off) → no widget, no token.
// - VITE_PAYMENT_METHODS: the methods offered, comma list of VNPAY | MOMO | MOCK, in that order of display
//   (the api's PAYMENT_METHODS; refused ones answer PAYMENT_METHOD_UNAVAILABLE). Default VNPAY,MOMO;
//   `pnpm pages:build` (local / compose images) sets MOCK.
// - VITE_PAYMENT_HOSTS: the gateway hosts the checkout may send the buyer to (https only), comma list. Default in a
//   production build: pay.vnpay.vn and payment.momo.vn only. In a dev server or a local image
//   (VITE_PAYMENT_SANDBOX=1, set by pnpm pages:build) also the sandboxes: VNPay sandbox.vnpayment.vn and
//   sandbox.vnpaytest.vn (the sandbox now sends buyers to the second), MoMo test-payment.momo.vn. The mock
//   gateway's page is on this origin, always allowed. A payUrl elsewhere is refused (no redirect, no new
//   attempt): set this when a gateway moves its pay page.
const KNOWN = ['VNPAY', 'MOMO', 'MOCK'];

export function parseMethods(raw: string | undefined | null): string[] {
  const list = (raw ?? '').split(',').map((m) => m.trim().toUpperCase()).filter((m) => KNOWN.includes(m));
  return list.length ? [...new Set(list)] : ['VNPAY', 'MOMO'];
}

export const TURNSTILE_SITE_KEY: string | null = (import.meta.env.VITE_TURNSTILE_SITE_KEY as string | undefined)?.trim() || null;
export const PAYMENT_METHODS: string[] = parseMethods(import.meta.env.VITE_PAYMENT_METHODS as string | undefined);

// The gateways' real pay pages, and their test (sandbox) pages. A production bundle only allows the real ones by
// default; the sandbox ones are added in a dev server and in local images (pnpm pages:build sets
// VITE_PAYMENT_SANDBOX=1). VITE_PAYMENT_HOSTS replaces either list.
export const PRODUCTION_PAYMENT_HOSTS = ['pay.vnpay.vn', 'payment.momo.vn'];
export const SANDBOX_PAYMENT_HOSTS = ['sandbox.vnpayment.vn', 'sandbox.vnpaytest.vn', 'test-payment.momo.vn'];

// sandboxBuild: this bundle may send buyers to a gateway's sandbox by default.
export function sandboxBuild(env: { DEV?: boolean; VITE_PAYMENT_SANDBOX?: string }): boolean {
  return env.DEV === true || env.VITE_PAYMENT_SANDBOX?.trim() === '1';
}

const SANDBOX = sandboxBuild(import.meta.env as { DEV?: boolean; VITE_PAYMENT_SANDBOX?: string });

export function parseHosts(raw: string | undefined | null, sandbox: boolean = SANDBOX): string[] {
  const list = (raw ?? '').split(',').map((h) => h.trim().toLowerCase()).filter((h) => /^[a-z0-9.-]+(:\d+)?$/.test(h));
  if (list.length) return [...new Set(list)];
  return sandbox ? [...PRODUCTION_PAYMENT_HOSTS, ...SANDBOX_PAYMENT_HOSTS] : [...PRODUCTION_PAYMENT_HOSTS];
}

export const PAYMENT_HOSTS: string[] = parseHosts(import.meta.env.VITE_PAYMENT_HOSTS as string | undefined);
