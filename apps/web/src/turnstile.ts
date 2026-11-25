// Cloudflare Turnstile on the checkout (07 §8.1): the managed widget, action "checkout", rendered only when the
// build has a site key (VITE_TURNSTILE_SITE_KEY; none in dev / test, where the api runs CHECKOUT_TURNSTILE=off).
// Tokens are single-use: token() hands the current one out once and resets the widget so the next attempt
// gets a fresh one; reset() drops it (after BOT_CHECK_FAILED).
export interface TurnstileOptions {
  sitekey: string;
  action?: string;
  appearance?: 'always' | 'execute' | 'interaction-only';
  language?: string;
  callback?: (token: string) => void;
  'expired-callback'?: () => void;
  'error-callback'?: () => void;
}
export interface TurnstileApi {
  render(el: HTMLElement, o: TurnstileOptions): string | undefined;
  reset(id?: string): void;
}

const SCRIPT = 'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit';

/** Loads the Turnstile script once and resolves with window.turnstile. */
export function loadTurnstile(doc: Document = document, timeoutMs = 15_000): Promise<TurnstileApi> {
  const w = globalThis as unknown as { turnstile?: TurnstileApi };
  if (w.turnstile) return Promise.resolve(w.turnstile);
  return new Promise((resolve, reject) => {
    const s = doc.createElement('script');
    s.src = SCRIPT;
    s.async = true;
    const timer = setTimeout(() => reject(new Error('turnstile: load timeout')), timeoutMs);
    s.onload = () => {
      clearTimeout(timer);
      if (w.turnstile) resolve(w.turnstile);
      else reject(new Error('turnstile: no api'));
    };
    s.onerror = () => {
      clearTimeout(timer);
      reject(new Error('turnstile: load failed'));
    };
    doc.head.append(s);
  });
}

export class TurnstileWidget {
  readonly enabled: boolean;
  private api: TurnstileApi | null = null;
  private id: string | undefined;
  private current: string | null = null;
  private waiters: Array<(t: string) => void> = [];
  private loading: Promise<void> | null = null;

  constructor(
    private readonly siteKey: string | null | undefined,
    private readonly el: HTMLElement,
    private readonly load: () => Promise<TurnstileApi> = () => loadTurnstile(),
    private readonly language = 'vi',
  ) {
    this.enabled = !!siteKey;
  }

  /** Loads and renders the widget (once). Rejects with BOT_CHECK_UNAVAILABLE when the script cannot load. */
  ready(): Promise<void> {
    if (!this.enabled) return Promise.resolve();
    this.loading ??= this.load().then((api) => {
      this.api = api;
      this.id = api.render(this.el, {
        sitekey: this.siteKey!,
        action: 'checkout',
        language: this.language,
        callback: (t) => {
          const w = this.waiters.shift();
          if (w) w(t);
          else this.current = t;
        },
        'expired-callback': () => { this.current = null; },
        'error-callback': () => { this.current = null; },
      });
    }, () => {
      this.loading = null; // a later attempt may load it
      throw new Error('BOT_CHECK_UNAVAILABLE');
    });
    return this.loading;
  }

  /** A fresh token for one attempt (undefined when off). Rejects BOT_CHECK_PENDING when none comes in time. */
  async token(timeoutMs = 30_000): Promise<string | undefined> {
    if (!this.enabled) return undefined;
    await this.ready();
    let t = this.current;
    this.current = null;
    if (!t) {
      t = await new Promise<string>((resolve, reject) => {
        const timer = setTimeout(() => {
          this.waiters = this.waiters.filter((w) => w !== done);
          reject(new Error('BOT_CHECK_PENDING'));
        }, timeoutMs);
        const done = (v: string) => { clearTimeout(timer); resolve(v); };
        this.waiters.push(done);
      });
    }
    this.api?.reset(this.id); // single-use: the widget fetches the next one now
    return t;
  }

  /** Drops the current token and asks for a new one (BOT_CHECK_FAILED). */
  reset(): void {
    this.current = null;
    this.api?.reset(this.id);
  }
}
