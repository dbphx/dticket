// Who is signed in, for the top bar: GET /v1/me (the buyer's own account), shown as a small chip (initial +
// name) next to "Đăng xuất". The name is the full name, else the phone or email masked.

export interface Me {
  id: string; email: string | null; emailVerified?: boolean; phone: string | null; phoneVerified?: boolean;
  fullName: string | null; locale?: string; status?: string;
  /** GET /v1/me since the password login: absent from older answers (treated as unknown, never as incomplete). */
  loginEmail?: string | null; username?: string | null; hasPassword?: boolean; dateOfBirth?: string | null;
  gender?: 'male' | 'female' | 'other' | 'undisclosed' | null; profileComplete?: boolean;
}

/** "+84912345678" → "•••• 5678"; "an@example.com" → "a***@example.com". */
export function maskContact(me: Pick<Me, 'phone' | 'email'>): string | null {
  if (me.phone && /\d{4}$/.test(me.phone)) return `•••• ${me.phone.slice(-4)}`;
  if (me.email && me.email.includes('@')) {
    const [user, domain] = me.email.split('@') as [string, string];
    return `${user.slice(0, 1)}***@${domain}`;
  }
  return null;
}

/** The name the bar shows: the full name, else the masked phone / email, else `fallback`. */
export function displayName(me: Me | null, fallback: string): string {
  const n = me?.fullName?.trim();
  if (n) return n;
  return (me && maskContact(me)) || fallback;
}

/** The avatar letter: the first letter of the last word of a Vietnamese name ("Nguyễn Văn An" → "A"). */
export function initialOf(name: string): string {
  const words = name.trim().split(/\s+/).filter((w) => /\p{L}/u.test(w));
  const w = words.length ? words[words.length - 1]! : '';
  const ch = [...w].find((c) => /\p{L}/u.test(c));
  return ch ? ch.toLocaleUpperCase('vi') : '•';
}

/** The chip: an initial in a circle and the name (truncated by CSS); the full name and contact as the tooltip. */
export function accountChip(doc: Document, me: Me | null, fallback: string, label: (name: string) => string): HTMLElement {
  const name = displayName(me, fallback);
  const chip = doc.createElement('span');
  chip.className = 'account';
  chip.id = 'account';
  chip.setAttribute('aria-label', label(name));
  chip.setAttribute('role', 'img');
  const contact = me ? maskContact(me) : null;
  chip.title = contact && contact !== name ? `${name} · ${contact}` : name;
  const av = doc.createElement('span');
  av.className = 'avatar';
  av.setAttribute('aria-hidden', 'true');
  av.textContent = initialOf(name);
  const nm = doc.createElement('span');
  nm.className = 'account-name';
  nm.setAttribute('aria-hidden', 'true');
  nm.textContent = name;
  chip.append(av, nm);
  return chip;
}
