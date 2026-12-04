// The verification step before the queue (spec 06 §7.2 step 4, §7.3, §8.1; GO-API-132): a fresh Cloudflare
// Turnstile token (managed widget, turnstile.ts) for every join (action wr-join) and, when the server asks for one,
// for redeem (action wr-redeem: the session runs turnstileMode=strict, or the buyer is flagged — the server answers
// 403 BOT_CHECK_FAILED, with reason FLAGGED for a flagged buyer). Without a site key (unit tests, `pnpm dev`
// without keys) the dev token MOCK_TURNSTILE_TOKEN is sent instead, which the mock verifier accepts.
// Widget failures surface as WrApiError (status 0, code BOT_CHECK_UNAVAILABLE / BOT_CHECK_PENDING): not transient,
// so the page shows them through its error mechanism and the button stays usable for a retry.
import { WrApiError } from './queue-client.js';
import type { RedeemResp } from './types.js';

/** The dev token: accepted only by the mock verifier (TURNSTILE_MODE=mock, dev / test). */
export const MOCK_TURNSTILE_TOKEN = 'pass';
/** How long one attempt waits for a token: long enough for a person to solve an interactive challenge. */
export const TOKEN_WAIT_MS = 120_000;

/** A Turnstile widget as this module uses it (turnstile.ts TurnstileWidget). */
export interface TokenSource {
  readonly enabled: boolean;
  ready(): Promise<void>;
  token(timeoutMs?: number): Promise<string | undefined>;
  reset(): void;
}

/** What the verification step shows (the page renders it next to "Vào hàng chờ"). */
export type BotCheckPhase = 'idle' | 'checking' | 'interactive' | 'failed';

export class BotCheck {
  /** The server asked for a token at redeem once: every later redeem of this page brings one. */
  private redeemNeedsToken = false;

  constructor(
    private readonly join: TokenSource,
    private readonly redeem: TokenSource,
    private readonly onPhase: (p: BotCheckPhase) => void = () => {},
  ) {}

  get enabled(): boolean {
    return this.join.enabled;
  }

  /** Loads the widget early (no token is used): the script is fetched while the buyer reads the page. */
  warm(): void {
    if (this.join.enabled) this.join.ready().catch(() => { /* reported on the attempt */ });
  }

  /** A fresh token for one join attempt. */
  joinToken(): Promise<string> {
    return this.take(this.join);
  }

  /** The join was refused BOT_CHECK_FAILED: drop whatever the widget holds; the next attempt solves anew. */
  joinRefused(): void {
    this.join.reset();
  }

  /**
   * Redeems with the verification the server asks for: no token at first (the usual session, managed mode),
   * then — on 403 BOT_CHECK_FAILED (strict, or FLAGGED) — a fresh wr-redeem token and one more try. Without a
   * site key every redeem carries the dev token, as before.
   */
  async redeemWith(call: (turnstileToken?: string) => Promise<RedeemResp>): Promise<RedeemResp> {
    if (!this.redeem.enabled) return call(MOCK_TURNSTILE_TOKEN);
    if (!this.redeemNeedsToken) {
      try {
        return await call(undefined);
      } catch (e) {
        if (!isBotCheckFailed(e)) throw e;
        this.redeemNeedsToken = true;
      }
    }
    try {
      return await call(await this.take(this.redeem));
    } catch (e) {
      if (isBotCheckFailed(e)) this.redeem.reset();
      throw e;
    }
  }

  private async take(w: TokenSource): Promise<string> {
    if (!w.enabled) return MOCK_TURNSTILE_TOKEN;
    this.onPhase('checking');
    try {
      const t = await w.token(TOKEN_WAIT_MS);
      this.onPhase('idle');
      if (!t) throw new WrApiError(0, 'BOT_CHECK_PENDING');
      return t;
    } catch (e) {
      this.onPhase('failed');
      if (e instanceof WrApiError) throw e;
      const code = e instanceof Error && e.message === 'BOT_CHECK_PENDING' ? 'BOT_CHECK_PENDING' : 'BOT_CHECK_UNAVAILABLE';
      throw new WrApiError(0, code);
    }
  }
}

export function isBotCheckFailed(e: unknown): boolean {
  return e instanceof WrApiError && e.code === 'BOT_CHECK_FAILED';
}
