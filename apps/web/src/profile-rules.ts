// The account rules the api enforces (identity password.go / profile.go), mirrored for instant feedback in the
// "Thông tin tài khoản" form, the account page and the password change. The server stays the authority: its
// per-field VALIDATION_FAILED issues are mapped onto the same problems (serverProblems).
import { ApiError } from './api.js';
import { validBuyerEmail } from './checkout-model.js';
import { cleanFullName } from './format.js';
import type { AccountProblem } from './i18n.js';

export const USERNAME_RE = /^[a-z][a-z0-9._]{2,29}$/;
export const MIN_PASSWORD = 8;
export const MAX_PASSWORD = 72;
export const GENDERS = ['male', 'female', 'other', 'undisclosed'] as const;
export type Gender = (typeof GENDERS)[number];

/** The username as stored: trimmed, lower-cased (the api compares it case-insensitively). */
export function normalizeUsername(raw: string): string {
  return raw.trim().toLowerCase();
}

export function usernameProblem(raw: string): AccountProblem | null {
  return USERNAME_RE.test(normalizeUsername(raw)) ? null : 'usernameRule';
}

// eslint-disable-next-line no-control-regex
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/;

/** CheckPasswordPolicy: 8–72 characters, no control character, a letter and a digit, not the username / phone. */
export function passwordProblem(pw: string, username: string, phone: string | null | undefined): AccountProblem | null {
  if (pw === '') return 'passwordRequired';
  if (CONTROL.test(pw)) return 'passwordChars';
  const n = [...pw].length;
  if (n < MIN_PASSWORD || n > MAX_PASSWORD) return 'passwordLength';
  if (!/\p{L}/u.test(pw) || !/[0-9]/.test(pw)) return 'passwordWeak';
  const u = username.trim();
  if (u && pw.trim().toLowerCase() === u.toLowerCase()) return 'passwordIdentity';
  if (phone) {
    const forms = [phone, phone.replace(/^\+/, '')];
    if (phone.startsWith('+84')) forms.push('0' + phone.slice(3));
    if (forms.includes(pw)) return 'passwordIdentity';
  }
  return null;
}

/** Today in Vietnam (UTC+7) as [year, month 1–12, day]. */
function vnToday(now: Date): [number, number, number] {
  const t = new Date(now.getTime() + 7 * 3600_000);
  return [t.getUTCFullYear(), t.getUTCMonth() + 1, t.getUTCDate()];
}

/** Optional date of birth: "" is fine; else a real YYYY-MM-DD and an age of 13–120 today in Vietnam. */
export function dobProblem(v: string, now = new Date()): AccountProblem | null {
  if (v === '') return null;
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(v);
  if (!m) return 'dobInvalid';
  const [y, mo, d] = [Number(m[1]), Number(m[2]), Number(m[3])];
  const dt = new Date(Date.UTC(y, mo - 1, d));
  if (dt.getUTCFullYear() !== y || dt.getUTCMonth() !== mo - 1 || dt.getUTCDate() !== d) return 'dobInvalid';
  const [ty, tm, td] = vnToday(now);
  let age = ty - y;
  if (tm < mo || (tm === mo && td < d)) age--;
  return age < 13 || age > 120 ? 'dobAge' : null;
}

export function emailProblem(v: string): AccountProblem | null {
  return v.trim() === '' || validBuyerEmail(v) ? null : 'emailInvalid';
}

export function genderProblem(v: string): AccountProblem | null {
  return v === '' || (GENDERS as readonly string[]).includes(v) ? null : 'genderInvalid';
}

export interface DetailValues { fullName: string; email: string; dateOfBirth: string; gender: string }
export interface AccountValues extends DetailValues { username: string; password: string; confirm: string }
export type Problems = Partial<Record<string, AccountProblem>>;

/** The personal details (PATCH /v1/me and the account form). */
export function detailProblems(v: DetailValues, now = new Date()): Problems {
  const p: Problems = {};
  if (!cleanFullName(v.fullName)) p.fullName = 'nameInvalid';
  const e = emailProblem(v.email);
  if (e) p.email = e;
  const d = dobProblem(v.dateOfBirth, now);
  if (d) p.dateOfBirth = d;
  const g = genderProblem(v.gender);
  if (g) p.gender = g;
  return p;
}

/** The whole "Thông tin tài khoản" form (PUT /v1/me/account). */
export function accountProblems(v: AccountValues, phone: string | null | undefined, now = new Date()): Problems {
  const p: Problems = {};
  const u = usernameProblem(v.username);
  if (u) p.username = u;
  const pw = passwordProblem(v.password, normalizeUsername(v.username), phone);
  if (pw) p.password = pw;
  else if (v.confirm !== v.password) p.confirm = 'confirmMismatch';
  return { ...p, ...detailProblems(v, now) };
}

/** PUT /v1/me/account: the optional fields are left out when empty. */
export function accountBody(v: AccountValues): Record<string, string> {
  const b: Record<string, string> = {
    username: normalizeUsername(v.username), password: v.password, fullName: cleanFullName(v.fullName) ?? v.fullName.trim(),
  };
  const email = v.email.trim();
  if (email) b.email = email;
  if (v.dateOfBirth) b.dateOfBirth = v.dateOfBirth;
  if (v.gender) b.gender = v.gender;
  return b;
}

/** PATCH /v1/me: every detail, an empty one as null (clears it). */
export function detailsBody(v: DetailValues): Record<string, string | null> {
  return {
    fullName: cleanFullName(v.fullName) ?? v.fullName.trim(),
    email: v.email.trim() || null,
    dateOfBirth: v.dateOfBirth || null,
    gender: v.gender || null,
  };
}

/** One server field message (identity profile.go / password.go texts) as a problem. */
function problemOf(field: string, msg: string): AccountProblem {
  const m = msg.toLowerCase();
  switch (field) {
    case 'username':
      return m.includes('taken') ? 'usernameTaken' : 'usernameRule';
    case 'password':
    case 'newPassword':
      if (m === 'required') return 'passwordRequired';
      if (m.includes('characters') && /\d+-\d+/.test(m)) return 'passwordLength';
      if (m.includes('invalid characters')) return 'passwordChars';
      if (m.includes('letter') && m.includes('digit')) return 'passwordWeak';
      if (m.includes('username') || m.includes('phone')) return 'passwordIdentity';
      return 'invalid';
    case 'currentPassword':
      return m === 'required' ? 'currentRequired' : 'currentWrong';
    case 'fullName':
      return 'nameInvalid';
    case 'email':
      return 'emailInvalid';
    case 'dateOfBirth':
      return m.startsWith('age') ? 'dobAge' : 'dobInvalid';
    case 'gender':
      return 'genderInvalid';
    default:
      return 'invalid';
  }
}

/**
 * The per-field problems of an api refusal: VALIDATION_FAILED {fields: {name: message}} and USERNAME_TAKEN
 * (on the username). Null when the refusal is not about the fields (show it as a form error).
 */
export function serverProblems(e: unknown): Problems | null {
  if (!(e instanceof ApiError)) return null;
  if (e.code === 'USERNAME_TAKEN') return { username: 'usernameTaken' };
  if (e.code !== 'VALIDATION_FAILED') return null;
  const fields = e.details.fields;
  if (!fields || typeof fields !== 'object') return null;
  const p: Problems = {};
  for (const [k, v] of Object.entries(fields as Record<string, unknown>)) p[k] = problemOf(k, typeof v === 'string' ? v : '');
  return Object.keys(p).length ? p : null;
}
