// /account (signed-in only): "Thông tin cá nhân" (PATCH /v1/me; the username is shown, never edited) and
// "Mật khẩu" (#password, PUT /v1/me/password). An account without username / password gets the one-time
// "Thông tin tài khoản" form instead (PUT /v1/me/account); /account?setup=1&next=… is that form right after a
// sign-in, with "Để sau" back to `next`. /account?reset=1#password comes from "Quên mật khẩu": a fresh phone
// sign-in may set a new password without the current one (the api decides; the field is marked optional).
import type { Me } from './account.js';
import {
  accountForm, detailRows, detailValues, fieldRow, Fields, messageBox, rowsOnly, setMessage, showApiError, type Row,
} from './account-form.js';
import { go } from './go.js';
import { loginUrl, safeNext } from './nav.js';
import { detailProblems, detailsBody, MAX_PASSWORD, passwordProblem, serverProblems, type Problems } from './profile-rules.js';
import { $, shell } from './shell.js';

const { t, api, signedIn } = shell('account', 'Tài khoản');
const a = t.account;
const params = new URLSearchParams(location.search);
const setup = params.get('setup') === '1';
const reset = params.get('reset') === '1';
const next = safeNext(params.get('next'), location.origin);

const title = $('title');
const lead = $('lead');
const setupBox = $('setup');
const detailsSection = $('details');
const passwordSection = $('password');

title.textContent = a.pageTitle;
$('checking').textContent = t.loading;
$('details-title').textContent = a.personalTitle;
$('password-title').textContent = a.passwordTitle;
if (params.has('next')) {
  const back = $('back') as HTMLAnchorElement;
  back.href = next;
  back.textContent = a.back;
  $('back-row').hidden = false;
}

function done(): void {
  document.body.dataset.step = 'ready';
  $('checking').hidden = true;
}

function showLead(text: string | null): void {
  lead.textContent = text ?? '';
  lead.hidden = !text;
}

/** The one-time form (an account without username / password). */
function renderSetup(me: Me): void {
  title.textContent = a.setupTitle;
  document.title = `${a.setupTitle} — DTicket`;
  showLead(a.setupLead);
  const f = accountForm(document, {
    t, api, me, submitLabel: a.save,
    later: setup ? { label: a.later, onClick: () => go.replace(next) } : undefined,
    onDone: (p) => {
      if (setup) return go.replace(next);
      void load(p); // completed from the account page itself: show the sections
    },
  });
  setupBox.replaceChildren(f.form);
  setupBox.hidden = false;
  detailsSection.hidden = true;
  passwordSection.hidden = true;
  done();
  f.focus();
}

function renderDetails(me: Me): void {
  const form = $('details-form') as HTMLFormElement;
  const fixed: Row[] = [];
  if (me.username) fixed.push(fieldRow(document, t, { id: 'p-username', label: a.username, autocomplete: 'username', readOnly: true, value: me.username }));
  if (me.phone) fixed.push(fieldRow(document, t, { id: 'p-phone', label: a.phone, type: 'tel', autocomplete: 'tel', readOnly: true, value: me.phone }));
  const rows = detailRows(document, t, 'p-', me);
  const fields = new Fields(t, rows);
  const check = () => detailProblems(detailValues(fields));
  fields.live(check);
  const err = messageBox(document, 'details-error');
  const ok = messageBox(document, 'details-done', 'note');
  const submit = document.createElement('button');
  submit.type = 'submit';
  submit.className = 'primary';
  submit.id = 'details-save';
  submit.textContent = a.saveProfile;
  const actions = document.createElement('div');
  actions.className = 'actions';
  actions.append(submit);
  form.replaceChildren(...fixed.map((r) => r.row), ...Object.values(rows).map((r) => r.row), err, ok, actions);
  let busy = false;
  form.onsubmit = async (ev) => {
    ev.preventDefault();
    if (busy) return;
    setMessage(err, null);
    setMessage(ok, null);
    const first = fields.show(check());
    if (first) {
      setMessage(err, a.fixFields);
      first.focus();
      return;
    }
    busy = true;
    submit.disabled = true;
    submit.textContent = a.saving;
    try {
      const r = await api.call<Me>('PATCH', '/v1/me', { auth: true, body: detailsBody(detailValues(fields)) });
      const p = r.data;
      if (p) {
        rows.fullName!.input.value = p.fullName ?? '';
        rows.email!.input.value = p.email ?? '';
        rows.dateOfBirth!.input.value = p.dateOfBirth ?? '';
        rows.gender!.input.value = p.gender ?? '';
      }
      setMessage(ok, a.profileSaved);
    } catch (e) {
      const bad = rowsOnly(serverProblems(e), rows);
      const firstBad = bad ? fields.show(bad) : null;
      if (firstBad) {
        setMessage(err, a.fixFields);
        firstBad.focus();
      } else {
        showApiError(err, t, e);
      }
    } finally {
      busy = false;
      submit.disabled = false;
      submit.textContent = a.saveProfile;
    }
  };
  detailsSection.hidden = false;
}

function renderPassword(me: Me): void {
  const form = $('password-form') as HTMLFormElement;
  const note = $('reset-note');
  let optional = reset;
  note.textContent = a.resetNote;
  note.hidden = !reset;
  // for password managers: whose password this is
  const who = document.createElement('input');
  who.type = 'text';
  who.hidden = true;
  who.setAttribute('autocomplete', 'username');
  who.value = me.username ?? '';
  who.tabIndex = -1;
  who.setAttribute('aria-hidden', 'true');
  const rows: Record<string, Row> = {
    currentPassword: fieldRow(document, t, { id: 'pw-current', label: optional ? a.currentOptional : a.current, type: 'password', autocomplete: 'current-password', maxLength: MAX_PASSWORD }),
    newPassword: fieldRow(document, t, { id: 'pw-new', label: a.newPassword, hint: a.passwordHint, type: 'password', autocomplete: 'new-password', required: true, maxLength: MAX_PASSWORD }),
    confirm: fieldRow(document, t, { id: 'pw-confirm', label: a.confirmNew, type: 'password', autocomplete: 'new-password', required: true, maxLength: MAX_PASSWORD }),
  };
  if (!optional) rows.currentPassword!.input.required = true;
  const fields = new Fields(t, rows);
  const check = (): Problems => {
    const p: Problems = {};
    const np = passwordProblem(fields.value('newPassword'), me.username ?? '', me.phone);
    if (np) p.newPassword = np;
    else if (fields.value('confirm') !== fields.value('newPassword')) p.confirm = 'confirmMismatch';
    return p;
  };
  fields.live(check);
  const err = messageBox(document, 'password-error');
  const ok = messageBox(document, 'password-done', 'note');
  const submit = document.createElement('button');
  submit.type = 'submit';
  submit.className = 'primary';
  submit.id = 'password-save';
  submit.textContent = a.changePassword;
  const actions = document.createElement('div');
  actions.className = 'actions';
  actions.append(submit);
  form.replaceChildren(who, ...Object.values(rows).map((r) => r.row), err, ok, actions);
  let busy = false;
  form.onsubmit = async (ev) => {
    ev.preventDefault();
    if (busy || submit.disabled) return;
    setMessage(err, null);
    setMessage(ok, null);
    const first = fields.show(check());
    if (first) {
      setMessage(err, a.fixFields);
      first.focus();
      return;
    }
    const current = fields.value('currentPassword');
    const body: Record<string, string> = { newPassword: fields.value('newPassword') };
    if (current) body.currentPassword = current;
    busy = true;
    submit.disabled = true;
    submit.textContent = a.saving;
    let wait = false;
    try {
      await api.call('PUT', '/v1/me/password', { auth: true, body });
      for (const r of Object.values(rows)) r.input.value = '';
      fields.show({});
      setMessage(ok, a.passwordChanged);
      // the reset is used up: a later change needs the (new) current password
      optional = false;
      note.hidden = true;
      rows.currentPassword!.label.textContent = a.current;
      rows.currentPassword!.input.required = true;
    } catch (e) {
      const bad = rowsOnly(serverProblems(e), rows);
      const firstBad = bad ? fields.show(bad) : null;
      if (firstBad) {
        setMessage(err, a.fixFields);
        firstBad.focus();
      } else {
        wait = true;
        showApiError(err, t, e, () => { submit.disabled = false; });
      }
    } finally {
      busy = false;
      submit.textContent = a.changePassword;
      if (!wait) submit.disabled = false;
    }
  };
  passwordSection.hidden = false;
  if (reset || location.hash === '#password') {
    passwordSection.scrollIntoView?.({ block: 'start' });
    (optional ? rows.newPassword! : rows.currentPassword!).input.focus();
  }
}

async function load(known?: Me | null): Promise<void> {
  let me = known ?? null;
  if (!me) {
    try {
      me = (await api.call<Me>('GET', '/v1/me', { auth: true })).data;
    } catch {
      done();
      setMessage($('load-error'), a.loadFailed);
      return;
    }
  }
  if (me.profileComplete === false) return renderSetup(me);
  if (setup) return go.replace(next); // nothing left to set up
  setupBox.hidden = true;
  title.textContent = a.pageTitle;
  document.title = `${a.pageTitle} — DTicket`;
  showLead(null);
  renderDetails(me);
  renderPassword(me);
  done();
}

void signedIn.then((ok) => {
  if (!ok) return go.replace(loginUrl(location.pathname + location.search + location.hash));
  void load();
});
