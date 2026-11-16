// Tiny stand-in for the real checkout (ruling 7): POST /v1/me/orders with the access token and the
// admission token the waiting page left in sessionStorage, then show the outcome.
import { pickStrings } from './i18n.js';
import { ACCESS_KEY, ADMISSION_KEY, memoryStorage, sget } from './session.js';

const t = pickStrings(navigator.language);
const out = document.getElementById('result')!;
document.documentElement.lang = t.lang;
document.title = `${t.checkout.title} — dticket`;
document.getElementById('title')!.textContent = t.checkout.title;

let session: Storage;
try {
  session = window.sessionStorage;
} catch {
  session = memoryStorage();
}

async function run(): Promise<void> {
  const access = sget(session, ACCESS_KEY);
  let admission: string | null = null;
  try {
    admission = (JSON.parse(sget(session, ADMISSION_KEY) ?? 'null') as { admission?: string } | null)?.admission ?? null;
  } catch {
    admission = null;
  }
  if (!access || !admission) {
    out.textContent = t.checkout.noAdmission;
    document.body.dataset.result = 'NO_ADMISSION';
    return;
  }
  out.textContent = t.checkout.creating;
  try {
    const res = await fetch('/v1/me/orders', {
      method: 'POST',
      headers: { authorization: `Bearer ${access}`, 'x-admission-token': admission, 'content-type': 'application/json' },
      body: '{}',
      credentials: 'same-origin',
    });
    const body = (await res.json().catch(() => null)) as { orderId?: string; error?: { code?: string } } | null;
    if (res.status === 201 && body?.orderId) {
      out.textContent = t.checkout.created(body.orderId);
      document.body.dataset.result = '201';
    } else {
      const code = body?.error?.code ?? `HTTP_${res.status}`;
      out.textContent = t.checkout.failed(code);
      document.body.dataset.result = code;
    }
  } catch {
    out.textContent = t.checkout.failed('NETWORK');
    document.body.dataset.result = 'NETWORK';
  }
}

void run();
