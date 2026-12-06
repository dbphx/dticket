// The "Thông tin tài khoản" form (sign-up after the phone code, and the one-time setup of an older account on
// /account?setup=1): username, password + confirm, full name, and optional e-mail, date of birth and gender,
// sent once as PUT /v1/me/account. Also the field builders the account page reuses. Every text is set with
// textContent; each input has its label, hint and error tied to it (aria-describedby).
import { clamp } from './clamp.js';
import { ApiError, type Api } from './api.js';
import type { Me } from './account.js';
import { errorMessage, type Strings } from './i18n.js';
import {
  accountBody, accountProblems, GENDERS, MAX_PASSWORD, serverProblems, type AccountValues, type DetailValues, type Problems,
} from './profile-rules.js';
import { showWithCountdown, stopCountdown } from './retry-countdown.js';

type Control = HTMLInputElement | HTMLSelectElement;

export interface Row { row: HTMLElement; input: Control; label: HTMLLabelElement; error: HTMLElement }

export interface RowOptions {
  id: string;
  label: string;
  type?: string;
  autocomplete?: string;
  hint?: string;
  required?: boolean;
  maxLength?: number;
  readOnly?: boolean;
  value?: string | null;
  options?: Array<[string, string]>;
  attrs?: Record<string, string>;
}

/** A labelled field: label, input (or select), optional hint, an error line; with the password toggle for passwords. */
export function fieldRow(doc: Document, t: Strings, o: RowOptions): Row {
  const row = doc.createElement('div');
  row.className = 'field';
  row.id = `${o.id}-field`;
  const label = doc.createElement('label');
  label.htmlFor = o.id;
  label.id = `${o.id}-lbl`;
  label.textContent = o.label;
  let input: Control;
  if (o.options) {
    const sel = doc.createElement('select');
    for (const [v, text] of o.options) {
      const opt = doc.createElement('option');
      opt.value = v;
      opt.textContent = text;
      sel.append(opt);
    }
    input = sel;
  } else {
    const inp = doc.createElement('input');
    inp.type = o.type ?? 'text';
    if (o.maxLength) inp.maxLength = o.maxLength;
    if (o.readOnly) inp.readOnly = true;
    input = inp;
  }
  input.id = o.id;
  input.name = o.id;
  if (o.autocomplete) input.setAttribute('autocomplete', o.autocomplete);
  if (o.required) input.required = true;
  for (const [k, v] of Object.entries(o.attrs ?? {})) input.setAttribute(k, v);
  if (o.value != null) input.value = o.value;
  const error = doc.createElement('span');
  error.className = 'field-error error';
  error.id = `${o.id}-error`;
  error.hidden = true;
  const described = [`${o.id}-error`];
  row.append(label);
  if (input instanceof HTMLInputElement && input.type === 'password') {
    const wrap = doc.createElement('div');
    wrap.className = 'pw';
    const toggle = doc.createElement('button');
    toggle.type = 'button';
    toggle.className = 'linkish pw-toggle';
    toggle.id = `${o.id}-toggle`;
    wrap.append(input, toggle);
    row.append(wrap);
    wirePasswordToggle(toggle, input, t);
  } else {
    row.append(input);
  }
  if (o.hint) {
    const hint = doc.createElement('span');
    hint.className = 'hint';
    hint.id = `${o.id}-hint`;
    clamp(hint, 2, o.hint); // a long hint: two lines and "…", whole on hover / tap (and to screen readers)
    row.append(hint);
    described.unshift(hint.id);
  }
  row.append(error);
  input.setAttribute('aria-describedby', described.join(' '));
  return { row, input, label, error };
}

/** "Hiện mật khẩu" / "Ẩn mật khẩu": switches the input between password and text (aria-pressed). */
export function wirePasswordToggle(btn: HTMLButtonElement, input: HTMLInputElement, t: Strings): void {
  const paint = () => {
    const shown = input.type === 'text';
    btn.textContent = shown ? t.login.hidePassword : t.login.showPassword;
    btn.setAttribute('aria-pressed', shown ? 'true' : 'false');
  };
  btn.setAttribute('aria-controls', input.id);
  btn.addEventListener('click', () => {
    input.type = input.type === 'password' ? 'text' : 'password';
    paint();
  });
  paint();
}

/** The rows of a form by field name, with their problems shown in place. */
export class Fields {
  constructor(readonly t: Strings, readonly rows: Record<string, Row>) {}

  value(name: string): string {
    return this.rows[name]?.input.value ?? '';
  }

  /** Shows `problems` (and clears the other rows); returns the first input with a problem. */
  show(problems: Problems, only?: string[]): Control | null {
    let first: Control | null = null;
    for (const [name, r] of Object.entries(this.rows)) {
      if (only && !only.includes(name)) continue;
      const p = problems[name];
      r.error.textContent = p ? this.t.account.problems[p] : '';
      r.error.hidden = !p;
      if (p) {
        r.input.setAttribute('aria-invalid', 'true');
        first ??= r.input;
      } else {
        r.input.removeAttribute('aria-invalid');
      }
    }
    return first;
  }

  /** Instant feedback: a field is checked when it is left, and again as it is typed in once it was wrong. */
  live(check: () => Problems): void {
    for (const [name, r] of Object.entries(this.rows)) {
      if (r.input.hasAttribute('readonly')) continue;
      r.input.addEventListener('blur', () => {
        if (r.input.value !== '' || r.input.getAttribute('aria-invalid') === 'true') this.show(check(), [name]);
      });
      r.input.addEventListener('input', () => {
        if (r.input.getAttribute('aria-invalid') === 'true') this.show(check(), [name]);
      });
    }
  }
}

/** A form-level message box (role=alert). */
export function messageBox(doc: Document, id: string, cls = 'error'): HTMLElement {
  const p = doc.createElement('p');
  p.className = cls;
  p.id = id;
  p.hidden = true;
  if (cls === 'error') p.setAttribute('role', 'alert');
  else p.setAttribute('role', 'status');
  return p;
}

export function setMessage(box: HTMLElement, text: string | null): void {
  stopCountdown(box);
  box.textContent = text ?? '';
  box.hidden = !text;
}

/** An api refusal in `box`; a wait in it ("Thử lại sau 12 giây") counts down. */
export function showApiError(box: HTMLElement, t: Strings, e: unknown, onDone?: () => void): void {
  box.hidden = false;
  const d = showWithCountdown(box, e, { render: (x) => errorMessage(t, x), doneText: t.canRetry, onDone });
  if (d === null) onDone?.();
}

/** Full name, e-mail, date of birth, gender: the personal details (account form and account page). */
export function detailRows(doc: Document, t: Strings, prefix: string, me: Me | null): Record<string, Row> {
  const a = t.account;
  const today = new Date(Date.now() + 7 * 3600_000).toISOString().slice(0, 10);
  return {
    fullName: fieldRow(doc, t, {
      id: `${prefix}full-name`, label: a.fullName, hint: a.fullNameHint, autocomplete: 'name', required: true, maxLength: 100,
      value: me?.fullName ?? '',
    }),
    email: fieldRow(doc, t, {
      id: `${prefix}email`, label: a.email, hint: a.emailHint, type: 'email', autocomplete: 'email', maxLength: 254,
      value: me?.email ?? '', attrs: { inputmode: 'email', autocapitalize: 'off', spellcheck: 'false' },
    }),
    dateOfBirth: fieldRow(doc, t, {
      id: `${prefix}dob`, label: a.dob, type: 'date', autocomplete: 'bday', value: me?.dateOfBirth ?? '', attrs: { max: today, min: '1900-01-01' },
    }),
    gender: fieldRow(doc, t, {
      id: `${prefix}gender`, label: a.gender, autocomplete: 'sex', value: me?.gender ?? '',
      options: [['', a.genders['']], ...GENDERS.map((g): [string, string] => [g, a.genders[g]])],
    }),
  };
}

export function detailValues(f: Fields): DetailValues {
  return { fullName: f.value('fullName'), email: f.value('email'), dateOfBirth: f.value('dateOfBirth'), gender: f.value('gender') };
}

export interface AccountFormOptions {
  t: Strings;
  api: Api;
  /** Prefill (an older account may have a name, an e-mail…), and the phone the password must not equal. */
  me: Me | null;
  submitLabel: string;
  /** Stored (the new profile), or already set by another tab (null). */
  onDone: (profile: Me | null) => void;
  /** "Để sau": leave without completing (the one-time setup only). */
  later?: { label: string; onClick: () => void };
  now?: () => Date;
}

export interface AccountForm { form: HTMLFormElement; fields: Fields; focus(): void }

export function accountForm(doc: Document, o: AccountFormOptions): AccountForm {
  const { t } = o;
  const a = t.account;
  const now = o.now ?? (() => new Date());
  const form = doc.createElement('form');
  form.id = 'account-form';
  form.noValidate = true;
  // a native submit must never carry the password in a query string
  form.method = 'post';
  form.action = doc.location?.pathname ?? '/account';
  const rows: Record<string, Row> = {
    username: fieldRow(doc, t, {
      id: 'acc-username', label: a.username, hint: a.usernameHint, autocomplete: 'username', required: true, maxLength: 30,
      attrs: { autocapitalize: 'none', spellcheck: 'false', inputmode: 'text' },
    }),
    password: fieldRow(doc, t, { id: 'acc-password', label: a.password, hint: a.passwordHint, type: 'password', autocomplete: 'new-password', required: true, maxLength: MAX_PASSWORD }),
    confirm: fieldRow(doc, t, { id: 'acc-confirm', label: a.confirm, type: 'password', autocomplete: 'new-password', required: true, maxLength: MAX_PASSWORD }),
    ...detailRows(doc, t, 'acc-', o.me),
  };
  const fields = new Fields(t, rows);
  const values = (): AccountValues => ({
    username: fields.value('username'), password: fields.value('password'), confirm: fields.value('confirm'), ...detailValues(fields),
  });
  const check = () => accountProblems(values(), o.me?.phone, now());
  fields.live(check);
  const err = messageBox(doc, 'acc-error');
  const actions = doc.createElement('div');
  actions.className = 'actions';
  const submit = doc.createElement('button');
  submit.type = 'submit';
  submit.className = 'primary';
  submit.id = 'acc-save';
  submit.textContent = o.submitLabel;
  actions.append(submit);
  if (o.later) {
    const later = doc.createElement('button');
    later.type = 'button';
    later.className = 'secondary';
    later.id = 'acc-later';
    later.textContent = o.later.label;
    later.addEventListener('click', o.later.onClick);
    actions.append(later);
  }
  form.append(...Object.values(rows).map((r) => r.row), err, actions);

  let busy = false;
  form.addEventListener('submit', async (ev) => {
    ev.preventDefault();
    if (busy) return;
    setMessage(err, null);
    const problems = check();
    const first = fields.show(problems);
    if (first) {
      setMessage(err, a.fixFields);
      first.focus();
      return;
    }
    busy = true;
    submit.disabled = true;
    submit.textContent = a.saving;
    try {
      const r = await o.api.call<Me>('PUT', '/v1/me/account', { auth: true, body: accountBody(values()) });
      o.onDone(r.data);
    } catch (e) {
      if (e instanceof ApiError && e.code === 'ACCOUNT_ALREADY_SET') {
        o.onDone(null);
        return;
      }
      const sp = rowsOnly(serverProblems(e), rows);
      const firstBad = sp ? fields.show(sp) : null;
      if (firstBad) {
        setMessage(err, a.fixFields);
        firstBad.focus();
      } else {
        showApiError(err, t, e);
      }
    } finally {
      busy = false;
      submit.disabled = false;
      submit.textContent = o.submitLabel;
    }
  });
  return { form, fields, focus: () => rows.username!.input.focus() };
}

/** Server problems on fields this form has (others are shown as a form error). */
export function rowsOnly(p: Problems | null, rows: Record<string, Row>): Problems | null {
  if (!p) return null;
  const out: Problems = {};
  for (const [k, v] of Object.entries(p)) if (rows[k]) out[k] = v;
  return Object.keys(out).length ? out : null;
}

