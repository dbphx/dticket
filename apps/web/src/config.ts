// Build-time settings (Vite env, baked into the bundle; nothing secret).
// - VITE_TURNSTILE_SITE_KEY: the Cloudflare Turnstile site key of the checkout (07 §8.1). Unset (dev / test,
//   where the api runs CHECKOUT_TURNSTILE=off) → no widget, no token.
// - VITE_PAYMENT_METHODS: the methods offered, comma list of VNPAY | MOMO | MOCK, in that order of display
//   (the api's PAYMENT_METHODS; refused ones answer PAYMENT_METHOD_UNAVAILABLE). Default VNPAY,MOMO;
//   `pnpm pages:build` (local / compose images) sets MOCK.
const KNOWN = ['VNPAY', 'MOMO', 'MOCK'];

export function parseMethods(raw: string | undefined | null): string[] {
  const list = (raw ?? '').split(',').map((m) => m.trim().toUpperCase()).filter((m) => KNOWN.includes(m));
  return list.length ? [...new Set(list)] : ['VNPAY', 'MOMO'];
}

export const TURNSTILE_SITE_KEY: string | null = (import.meta.env.VITE_TURNSTILE_SITE_KEY as string | undefined)?.trim() || null;
export const PAYMENT_METHODS: string[] = parseMethods(import.meta.env.VITE_PAYMENT_METHODS as string | undefined);
