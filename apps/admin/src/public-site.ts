// Where the buyer site lives, for "Xem trang công khai". The backoffice has its own origin (dev :8081, production
// admin.dticket.vn, spec 04 §4.1), so a relative /events/{slug} opened the backoffice, not the public page.
// VITE_PUBLIC_WEB_URL sets it at build time; without it: the dev edge (:8080) next to the dev backoffice
// (:8081), else the host without its "admin." label.

export function publicWebOrigin(loc: { protocol: string; hostname: string; port: string }, configured?: string): string {
  if (configured) return configured.replace(/\/+$/, '');
  if (loc.port === '8081') return `${loc.protocol}//${loc.hostname}:8080`;
  const host = loc.hostname.replace(/^admin\./, '');
  return `${loc.protocol}//${host}${loc.port ? `:${loc.port}` : ''}`;
}

export function publicEventUrl(slug: string, loc: { protocol: string; hostname: string; port: string }, configured?: string): string {
  return `${publicWebOrigin(loc, configured)}/events/${encodeURIComponent(slug)}`;
}
