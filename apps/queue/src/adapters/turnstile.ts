export type TurnstileAction = 'wr-join' | 'wr-redeem';

export interface TurnstileVerifier {
  verify(token: string | undefined, action: TurnstileAction, ip: string): Promise<boolean>;
}

export class MockTurnstileVerifier implements TurnstileVerifier {
  async verify(token: string | undefined, _action?: TurnstileAction, _ip?: string) { return token === 'pass'; }
}

const SITEVERIFY = 'https://challenges.cloudflare.com/turnstile/v0/siteverify';

export class RealTurnstileVerifier implements TurnstileVerifier {
  constructor(private readonly secret: string, private readonly fetchFn: typeof fetch = fetch) {}

  async verify(token: string | undefined, action: TurnstileAction, ip: string): Promise<boolean> {
    if (!token) return false;
    try {
      const res = await this.fetchFn(SITEVERIFY, {
        method: 'POST',
        headers: { 'content-type': 'application/x-www-form-urlencoded' },
        body: new URLSearchParams({ secret: this.secret, response: token, remoteip: ip }).toString(),
      });
      if (!res.ok) return false;
      const j = (await res.json()) as { success?: boolean; action?: string };
      return j.success === true && j.action === action;
    } catch {
      return false; // fail closed
    }
  }
}
