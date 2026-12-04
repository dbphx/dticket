// Cloudflare Turnstile, the managed widget, rendered only when the build has a site key (VITE_TURNSTILE_SITE_KEY;
// none in dev / test without keys). Used by the checkout (apps/web, action "checkout", 07 §8.1) and the waiting
// page (apps/waiting-page, actions "wr-join" / "wr-redeem", 06 §8.1). The two apps share no code: this file is
// copied byte for byte into both, and a drift test (apps/waiting-page/test/turnstile.test.ts) keeps them identical.
// Tokens are single-use (~300 s): token() hands the current one out once and resets the widget so the next attempt
// gets a fresh one; reset() drops it (after BOT_CHECK_FAILED). Failures reject with an Error whose message is a code:
// BOT_CHECK_UNAVAILABLE (script blocked / not loaded, or the widget reported an error) or BOT_CHECK_PENDING (no
// token in time, or an interactive challenge timed out). The widget retries by itself; the caller offers a retry.
export interface TurnstileOptions {
  sitekey: string;
  action?: string;
  appearance?: 'always' | 'execute' | 'interaction-only';
  language?: string;
  theme?: 'auto' | 'light' | 'dark';
  size?: 'normal' | 'flexible' | 'compact';
  execution?: 'render' | 'execute';
  'refresh-expired'?: 'auto' | 'manual' | 'never';
  callback?: (token: string) => void;
  'expired-callback'?: () => void;
  'error-callback'?: (code?: string) => boolean | void;
  'timeout-callback'?: () => void;
  'before-interactive-callback'?: () => void;
  'after-interactive-callback'?: () => void;
}
export interface TurnstileApi {
  render(el: HTMLElement, o: TurnstileOptions): string | undefined;
  reset(id?: string): void;
  /** Runs the challenge of a widget rendered with execution: 'execute'. */
  execute?(id?: string): void;
}

/** What the widget is doing, for a page that shows its state (the waiting page's verification step). */
export type TurnstileState = 'interactive' | 'solved' | 'expired' | 'error' | 'timeout';

/** How a page renders the widget: everything but the site key and the element. */
export interface TurnstileConfig {
  action?: string;
  appearance?: TurnstileOptions['appearance'];
  theme?: TurnstileOptions['theme'];
  size?: TurnstileOptions['size'];
  /**
   * 'execute' (the waiting page): the widget stays idle until an attempt asks for a token — no challenge runs
   * in the background while the buyer waits, and an expired token is not refreshed by itself. Default: the
   * widget solves on render and right after each token is used (the checkout).
   */
  execution?: 'render' | 'execute';
  onState?: (s: TurnstileState) => void;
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
    const timer = setTimeout(() => {
      s.remove(); // a later attempt adds a fresh tag
      reject(new Error('turnstile: load timeout'));
    }, timeoutMs);
    s.onload = () => {
      clearTimeout(timer);
      if (w.turnstile) resolve(w.turnstile);
      else reject(new Error('turnstile: no api'));
    };
    s.onerror = () => {
      clearTimeout(timer);
      s.remove();
      reject(new Error('turnstile: load failed'));
    };
    doc.head.append(s);
  });
}

interface Waiter { resolve: (t: string) => void; reject: (e: Error) => void }

export class TurnstileWidget {
  readonly enabled: boolean;
  private api: TurnstileApi | null = null;
  private id: string | undefined;
  private current: string | null = null;
  /** The widget failed (error / timeout) and has not produced a token since: the next attempt is told at once. */
  private failed: string | null = null;
  private waiters: Waiter[] = [];
  private loading: Promise<void> | null = null;

  constructor(
    private readonly siteKey: string | null | undefined,
    private readonly el: HTMLElement,
    private readonly load: () => Promise<TurnstileApi> = () => loadTurnstile(),
    private readonly language = 'vi',
    private readonly config: TurnstileConfig = {},
  ) {
    this.enabled = !!siteKey;
  }

  /** Loads and renders the widget (once). Rejects with BOT_CHECK_UNAVAILABLE when the script cannot load. */
  ready(): Promise<void> {
    if (!this.enabled) return Promise.resolve();
    const c = this.config;
    this.loading ??= this.load().then((api) => {
      this.api = api;
      const o: TurnstileOptions = {
        sitekey: this.siteKey!,
        action: c.action ?? 'checkout',
        language: this.language,
        callback: (t) => {
          this.failed = null;
          c.onState?.('solved');
          const w = this.waiters.shift();
          if (w) w.resolve(t);
          else this.current = t;
        },
        'expired-callback': () => {
          this.current = null; // the widget refreshes it by itself
          c.onState?.('expired');
        },
        'error-callback': () => {
          this.current = null;
          c.onState?.('error');
          this.fail('BOT_CHECK_UNAVAILABLE');
          return true; // handled here: no console error from the widget
        },
        'timeout-callback': () => {
          // an interactive challenge nobody solved in time: start a new one for the next attempt
          this.current = null;
          c.onState?.('timeout');
          this.api?.reset(this.id);
          this.fail('BOT_CHECK_PENDING');
        },
        'before-interactive-callback': () => c.onState?.('interactive'),
      };
      if (c.execution === 'execute') {
        o.execution = 'execute';
        o['refresh-expired'] = 'manual';
      }
      if (c.appearance) o.appearance = c.appearance;
      if (c.theme) o.theme = c.theme;
      if (c.size) o.size = c.size;
      this.id = api.render(this.el, o);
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
    if (!t && this.failed) {
      // the widget failed before this attempt: say so now and let it start over for the next one
      const code = this.failed;
      this.failed = null;
      this.api?.reset(this.id);
      throw new Error(code);
    }
    if (!t) {
      const run = this.config.execution === 'execute';
      if (run) {
        // idle until now: start a challenge for this attempt (reset first: the previous token was used)
        this.api?.reset(this.id);
        this.api?.execute?.(this.id);
      }
      t = await new Promise<string>((resolve, reject) => {
        const w: Waiter = {
          resolve: (v) => { clearTimeout(timer); resolve(v); },
          reject: (e) => { clearTimeout(timer); reject(e); },
        };
        const timer = setTimeout(() => {
          this.waiters = this.waiters.filter((x) => x !== w);
          reject(new Error('BOT_CHECK_PENDING'));
        }, timeoutMs);
        this.waiters.push(w);
      });
    }
    // single-use: the checkout's widget fetches the next one now; an 'execute' widget stays idle until asked
    if (this.config.execution !== 'execute') this.api?.reset(this.id);
    return t;
  }

  /** Drops the current token and asks for a new one (BOT_CHECK_FAILED). */
  reset(): void {
    this.current = null;
    this.failed = null;
    this.api?.reset(this.id);
  }

  private fail(code: string): void {
    const ws = this.waiters;
    if (ws.length === 0) this.failed = code; // nobody waits now: the next attempt learns it
    this.waiters = [];
    for (const w of ws) w.reject(new Error(code));
  }
}
