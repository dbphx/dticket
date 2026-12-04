// The ticket e-mails ("Email đã gửi"): GET /v1/admin/emails, GET /v1/admin/emails/{id}, POST …/{id}/resend.
// The html of a mail is shown in <iframe sandbox="" srcdoc=…>: an empty sandbox (no scripts, no same-origin,
// no forms, no popups) and a CSP meta that allows nothing but inline styles and data: images.
import { type AdminApi } from './api.js';
import { askInPage, h } from './dom.js';
import { errorMessage, formatVnTime } from './format.js';
import { traceHash } from './trace.js';

export interface EmailItem {
  id: string; orderId: string; eventId: string; to: string; subject: string; status: string; attempts: number;
  lastError: string | null; createdAt: string; sentAt: string | null; ticketCodes: string[];
}
export interface EmailDetail extends EmailItem { html: string; text: string }

export interface EmailFilter { status: string; orderId: string; eventId: string }

export const EMAIL_STATUS: Record<string, string> = { QUEUED: 'Đang chờ gửi', SENT: 'Đã gửi', LOGGED: 'Đã ghi (chưa gửi thật)', FAILED: 'Thất bại' };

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
  return h('iframe', { sandbox: '', srcdoc: mailFrameDoc(html), title: 'Nội dung email', class: 'mail-frame', 'data-mail-html': true });
}

function statusBadge(s: string): HTMLElement {
  return h('span', { class: `badge badge-mail-${s.toLowerCase()}`, 'data-status': s }, EMAIL_STATUS[s] ?? s);
}

export const EMAIL_FILTERS: [string, string][] = [['', 'Tất cả'], ['QUEUED', EMAIL_STATUS.QUEUED!], ['SENT', EMAIL_STATUS.SENT!],
  ['LOGGED', EMAIL_STATUS.LOGGED!], ['FAILED', EMAIL_STATUS.FAILED!]];

/** The table of e-mails, newest first; a row opens the detail. */
export async function emailsTable(api: AdminApi, filter: Partial<EmailFilter>, detailHref: (id: string) => string): Promise<HTMLElement> {
  const data = await api.call<{ items: EmailItem[] }>('GET', emailsPath(filter));
  if (!data.items.length) return h('p', { class: 'empty' }, 'Chưa có email nào.');
  return h('table', { class: 'grid', 'data-emails': true },
    h('thead', {}, h('tr', {}, ...['Thời gian', 'Người nhận', 'Tiêu đề', 'Trạng thái', 'Số lần', 'Lỗi', 'Mã vé', 'Đơn'].map((x) => h('th', {}, x)))),
    h('tbody', {}, ...data.items.map((m) => h('tr', { 'data-email': m.id, 'data-order': m.orderId },
      h('td', { class: 'small' }, h('a', { href: detailHref(m.id) }, formatVnTime(m.createdAt))),
      h('td', {}, m.to),
      h('td', {}, m.subject),
      h('td', {}, statusBadge(m.status)),
      h('td', { class: 'num' }, m.attempts),
      h('td', { class: 'small err-text' }, m.lastError ?? ''),
      h('td', {}, h('code', { class: 'small' }, m.ticketCodes.join(' '))),
      h('td', { class: 'small' }, m.orderId ? h('a', { href: traceHash({ kind: 'orderId', q: m.orderId }), 'data-link': 'trace' }, 'Truy vết') : '')))));
}

export interface EmailDetailHooks {
  onResent: () => void;
  onError: (message: string) => void;
}

/** One e-mail: facts, the html preview (sandboxed), the text part and "Gửi lại". */
export async function emailDetailView(api: AdminApi, id: string, hooks: EmailDetailHooks): Promise<HTMLElement> {
  const m = await api.call<EmailDetail>('GET', `/v1/admin/emails/${id}`);
  const resend = h('button', { type: 'button', 'data-act': 'resend', onclick: () => {
    askInPage(resend, `Gửi lại email này tới ${m.to}?`, 'Gửi lại', () => {
      resend.disabled = true;
      api.call('POST', `/v1/admin/emails/${id}/resend`, {}).then(() => hooks.onResent(), (e) => {
        resend.disabled = false;
        hooks.onError(errorMessage(e));
      });
    }, 'resend-email');
  } }, 'Gửi lại');
  if (m.status === 'QUEUED') { // a job is already on its way: the api answers 409 EMAIL_QUEUED
    resend.disabled = true;
    resend.title = 'Email đang chờ gửi';
  }
  return h('div', { class: 'email-detail', 'data-email': m.id },
    h('section', { class: 'card' },
      h('div', { class: 'show-head' }, h('h3', {}, m.subject), resend),
      h('p', { class: 'small' }, `Gửi tới ${m.to} · ${formatVnTime(m.createdAt)} · `, statusBadge(m.status), ` · ${m.attempts} lần`),
      m.lastError ? h('p', { class: 'small err-text' }, `Lỗi: ${m.lastError}`) : null,
      h('p', { class: 'small' }, 'Mã vé: ', h('code', {}, m.ticketCodes.join(' ') || '—'), ' · đơn ', h('code', {}, m.orderId))),
    h('section', { class: 'card' }, h('h3', {}, 'Nội dung (HTML)'), mailFrame(m.html)),
    h('section', { class: 'card' }, h('h3', {}, 'Nội dung (văn bản)'), h('pre', { class: 'mail-text' }, m.text)));
}
