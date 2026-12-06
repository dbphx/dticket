// The ticket e-mails ("Email đã gửi"): GET /v1/admin/emails, GET /v1/admin/emails/{id}, POST …/{id}/resend.
// The html of a mail is shown in <iframe sandbox="" srcdoc=…>: an empty sandbox (no scripts, no same-origin,
// no forms, no popups) and a CSP meta that allows nothing but inline styles and data: images.
import { type AdminApi } from './api.js';
import { askInPage, h } from './dom.js';
import { errorMessage, formatVnTime } from './format.js';
import { t, tKey } from './i18n.js';
import { traceHash } from './trace.js';

export interface EmailItem {
  id: string; orderId: string; eventId: string; to: string; subject: string; status: string; attempts: number;
  lastError: string | null; createdAt: string; sentAt: string | null; ticketCodes: string[];
}
export interface EmailDetail extends EmailItem { html: string; text: string }

export interface EmailFilter { status: string; orderId: string; eventId: string }

export const EMAIL_STATUSES = ['QUEUED', 'SENT', 'LOGGED', 'FAILED'] as const;

/** A mail status in words, in the page's language. */
export const emailStatusLabel = (s: string): string => tKey(`mail.status.${s}`) ?? s;

const CSP = "default-src 'none'; style-src 'unsafe-inline'; img-src data:";

export function emailsPath(f: Partial<EmailFilter>): string {
  const q = new URLSearchParams();
  if (f.status) q.set('status', f.status);
  if (f.orderId) q.set('orderId', f.orderId);
  if (f.eventId) q.set('eventId', f.eventId);
  const s = q.toString();
  return s ? `/v1/admin/emails?${s}` : '/v1/admin/emails';
}

/** The srcdoc of the preview: the CSP meta first, then the mail's own html. */
export function mailFrameDoc(html: string): string {
  return `<meta http-equiv="Content-Security-Policy" content="${CSP}">${html}`;
}

export function mailFrame(html: string): HTMLIFrameElement {
  return h('iframe', { sandbox: '', srcdoc: mailFrameDoc(html), title: t('mail.frame'), class: 'mail-frame', 'data-mail-html': true });
}

function statusBadge(s: string): HTMLElement {
  return h('span', { class: `badge badge-mail-${s.toLowerCase()}`, 'data-status': s }, emailStatusLabel(s));
}

/** The status filter tabs of the list ('' = all). */
export const emailFilters = (): [string, string][] => [['', t('common.all')], ...EMAIL_STATUSES.map((s): [string, string] => [s, emailStatusLabel(s)])];

/** The table of e-mails, newest first; a row opens the detail. */
export async function emailsTable(api: AdminApi, filter: Partial<EmailFilter>, detailHref: (id: string) => string): Promise<HTMLElement> {
  const data = await api.call<{ items: EmailItem[] }>('GET', emailsPath(filter));
  if (!data.items.length) return h('p', { class: 'empty' }, t('mail.empty'));
  return h('table', { class: 'grid', 'data-emails': true },
    h('thead', {}, h('tr', {}, ...[t('common.time'), t('mail.col.to'), t('mail.col.subject'), t('common.status'), t('mail.col.attempts'), t('mail.col.error'), t('mail.col.codes'), t('common.order')].map((x) => h('th', {}, x)))),
    h('tbody', {}, ...data.items.map((m) => h('tr', { 'data-email': m.id, 'data-order': m.orderId },
      h('td', { class: 'small' }, h('a', { href: detailHref(m.id) }, formatVnTime(m.createdAt))),
      h('td', {}, m.to),
      h('td', {}, m.subject),
      h('td', {}, statusBadge(m.status)),
      h('td', { class: 'num' }, m.attempts),
      h('td', { class: 'small err-text' }, m.lastError ?? ''),
      h('td', {}, h('code', { class: 'small' }, m.ticketCodes.join(' '))),
      h('td', { class: 'small' }, m.orderId ? h('a', { href: traceHash({ kind: 'orderId', q: m.orderId }), 'data-link': 'trace' }, t('common.trace')) : '')))));
}

export interface EmailDetailHooks {
  onResent: () => void;
  onError: (message: string) => void;
}

/** One e-mail: facts, the html preview (sandboxed), the text part and "Gửi lại". */
export async function emailDetailView(api: AdminApi, id: string, hooks: EmailDetailHooks): Promise<HTMLElement> {
  const m = await api.call<EmailDetail>('GET', `/v1/admin/emails/${id}`);
  const resend = h('button', { type: 'button', 'data-act': 'resend', onclick: () => {
    askInPage(resend, t('mail.resendAsk', m.to), t('mail.resend'), () => {
      resend.disabled = true;
      api.call('POST', `/v1/admin/emails/${id}/resend`, {}).then(() => hooks.onResent(), (e) => {
        resend.disabled = false;
        hooks.onError(errorMessage(e));
      });
    }, 'resend-email');
  } }, t('mail.resend'));
  if (m.status === 'QUEUED') { // a job is already on its way: the api answers 409 EMAIL_QUEUED
    resend.disabled = true;
    resend.title = t('mail.queuedTitle');
  }
  return h('div', { class: 'email-detail', 'data-email': m.id },
    h('section', { class: 'card' },
      h('div', { class: 'show-head' }, h('h3', {}, m.subject), resend),
      h('p', { class: 'small' }, t('mail.sentTo', m.to, formatVnTime(m.createdAt)), statusBadge(m.status), t('mail.attempts', m.attempts)),
      m.lastError ? h('p', { class: 'small err-text' }, t('mail.error', m.lastError)) : null,
      h('p', { class: 'small' }, t('mail.codes'), h('code', {}, m.ticketCodes.join(' ') || '—'), t('mail.order'), h('code', {}, m.orderId))),
    h('section', { class: 'card' }, h('h3', {}, t('mail.html')), mailFrame(m.html)),
    h('section', { class: 'card' }, h('h3', {}, t('mail.text')), h('pre', { class: 'mail-text' }, m.text)));
}
