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
  /** The widget's current token (undefined once reset). */
  getResponse?(id?: string): string | undefined;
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
/** Execute mode: how long a reset is given to settle, and the longest wait for an idle widget. */
const SETTLE_MS = 300;
const IDLE_WAIT_MS = 2_000;

/**
 * window.turnstile once the script has run. Not just "set": a browser exposes an element with id="turnstile" (the
 * checkout's widget box) as window.turnstile too, and that is no api.
 */
function turnstileApi(): TurnstileApi | null {
  const t = (globalThis as unknown as { turnstile?: unknown }).turnstile as Partial<TurnstileApi> | undefined;
  return t && typeof t.render === 'function' ? (t as TurnstileApi) : null;
}

/** Loads the Turnstile script once and resolves with window.turnstile. */
export function loadTurnstile(doc: Document = document, timeoutMs = 15_000): Promise<TurnstileApi> {
  const loaded = turnstileApi();
  if (loaded) return Promise.resolve(loaded);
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
      const api = turnstileApi();
      if (api) resolve(api);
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
  /** When the widget was last reset (execute mode waits for it to settle before running a challenge). */
  private resetAt = 0;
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
          this.resetWidget();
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
      this.resetWidget();
      throw new Error(code);
    }
    const execute = this.config.execution === 'execute';
    if (!t) {
      if (execute) await this.idle(); // execute only on an idle, settled widget (never right after a reset)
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
        if (execute) this.api?.execute?.(this.id); // the waiter is in place before the challenge can answer
      });
    }
    // single-use: reset only once the token is handed out. The checkout's widget then solves the next one at once;
    // an 'execute' widget goes back to idle and solves nothing until the next attempt asks.
    this.resetWidget();
    return t;
  }

  /** Drops the current token and asks for a new one (BOT_CHECK_FAILED). */
  reset(): void {
    this.current = null;
    this.failed = null;
    this.resetWidget();
  }

  private resetWidget(): void {
    if (!this.api) return;
    this.api.reset(this.id);
    this.resetAt = Date.now();
  }

  /**
   * Execute mode: wait until the widget is idle — the reset's iframe reload has settled (SETTLE_MS) and it holds
   * no token (getResponse) — at most IDLE_WAIT_MS. Cloudflare documents no "idle" callback; calling execute() on a
   * widget that still holds a token returns that token again ("already executed").
   */
  private async idle(): Promise<void> {
    const until = Date.now() + IDLE_WAIT_MS;
    while (Date.now() < until) {
      const settled = Date.now() - this.resetAt >= SETTLE_MS;
      const empty = !this.api?.getResponse?.(this.id);
      if (settled && empty) return;
      await new Promise((r) => setTimeout(r, 50));
    }
  }

  private fail(code: string): void {
    const ws = this.waiters;
    if (ws.length === 0) this.failed = code; // nobody waits now: the next attempt learns it
    this.waiters = [];
    for (const w of ws) w.reject(new Error(code));
  }
}
