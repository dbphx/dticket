// Where a buyer goes right after signing in (spec 04 §1.3): always straight to `next`, whatever the profile.
// An account without username / password / name is reminded only by the top bar's "Hoàn tất tài khoản" link
// (/account?setup=1). The one exception is "Quên mật khẩu": its phone sign-in lands on the password section.

export interface SignedInMe { profileComplete?: boolean }

export function setupUrl(next: string): string {
  return `/account?setup=1&next=${encodeURIComponent(next)}`;
}

/** The password section of the account page after a "Quên mật khẩu" phone sign-in. */
export function resetUrl(next: string): string {
  return `/account?reset=1&next=${encodeURIComponent(next)}#password`;
}

/**
 * The page after a sign-in: `next`. `reset`: the buyer came through "Quên mật khẩu" (a phone sign-in to set a new
 * password): the password section, or the setup form when the account has no password yet.
 */
export function afterSignIn(o: { me: SignedInMe | null; next: string; reset?: boolean }): string {
  if (o.reset && o.me) return o.me.profileComplete === false ? setupUrl(o.next) : resetUrl(o.next);
  return o.next;
}
