// WCAG contrast of every text / background (and UI / background) token pair the pages use, light and dark.
// Buyer pages: the colour tokens of apps/web/src/style.css (the shared block is the waiting page's too).
// Backoffice: the tokens of apps/admin/src/style.css (dark by default, light under prefers-color-scheme: light).
//   node tools/ui/contrast.mjs        prints the tables; exits 1 when a pair is under its minimum
import { readFileSync } from 'node:fs';

const read = (path) => readFileSync(new URL(path, import.meta.url), 'utf8');
const hexes = (body, into) => { for (const t of body.matchAll(/(--[a-z0-9-]+):\s*(#[0-9a-fA-F]{6})/g)) into[t[1]] = t[2].toLowerCase(); };

/** Token values of one theme: every `--name: #rrggbb` of the :root blocks outside / inside a colour-scheme media query. */
function themes(css, other) {
  const base = {}, over = {};
  const re = new RegExp(`@media \\(prefers-color-scheme: ${other}\\) \\{\\s*:root \\{([^}]*)\\}\\s*\\}|:root \\{([^}]*)\\}`, 'g');
  for (const m of css.matchAll(re)) hexes(m[1] ?? m[2], m[1] !== undefined ? over : base);
  return { base, over: { ...base, ...over } };
}

const lum = (hex) => {
  const c = [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16) / 255).map((v) => (v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4));
  return 0.2126 * c[0] + 0.7152 * c[1] + 0.0722 * c[2];
};
const ratio = (a, b) => { const x = lum(a), y = lum(b); return (Math.max(x, y) + 0.05) / (Math.min(x, y) + 0.05); };

// [foreground, background, minimum, where]. 4.5: body text; 3: large text (>= 24 px, or 18.7 px bold), UI parts, focus ring.
const PAIRS = [
  ['--fg', '--bg', 4.5, 'body text on the page'],
  ['--fg', '--card', 4.5, 'body text on a card'],
  ['--muted', '--bg', 4.5, 'secondary text on the page'],
  ['--muted', '--card', 4.5, 'secondary text on a card'],
  ['--muted', '--bg-glow', 4.5, 'secondary text on the page glow (mint)'],
  ['--muted', '--bg-glow-2', 4.5, 'secondary text on the page glow (sky)'],
  ['--muted', '--sky-soft', 4.5, 'hint text on the hot panel / tabs'],
  ['--muted', '--accent-soft', 4.5, 'hint text on the hot panel (mint end)'],
  ['--fg', '--sky-soft', 4.5, 'text on the hold / timer / message / note panels'],
  ['--accent-ink', '--accent', 4.5, 'button text on the button gradient (start)'],
  ['--accent-ink', '--accent-2', 4.5, 'button text on the button gradient (end); hero, date chip, ticket stub, avatar'],
  ['--accent', '--card', 3, 'filled button (its fill) against a card; the --accent-edge outline is decoration'],
  ['--sun-ink', '--sun', 4.5, '"Mới mở bán" (hot) chip, warm accent'],
  ['--accent', '--card', 4.5, 'prices, eyebrow, zone price on a card'],
  ['--accent', '--bg', 4.5, 'logo "D", prices on the page'],
  ['--accent', '--accent-soft', 4.5, 'price chip, badge'],
  ['--sky', '--card', 4.5, 'links, show time, tabs'],
  ['--sky', '--bg', 4.5, 'links on the page'],
  ['--sky', '--sky-soft', 4.5, '"Sắp diễn ra" chip, hot heading on its panel'],
  ['--sky', '--accent-soft', 4.5, 'hot heading on its panel (mint end)'],
  ['--sky', '--board', 4.5, 'tab text / board highlights'],
  ['--ok', '--card', 4.5, 'ticket status "valid"'],
  ['--ok', '--ok-soft', 4.5, '"Đang bán" chip'],
  ['--ok', '--board', 4.5, 'order status on the board'],
  ['--board-ink', '--board', 4.5, 'board label'],
  ['--led', '--board', 3, 'board digits (large mono)'],
  ['--stub-ink', '--stub', 4.5, 'your number on the stub'],
  ['--danger', '--card', 4.5, 'inline error text'],
  ['--danger', '--bg', 4.5, 'inline error text on the page'],
  ['--danger-ink', '--danger-fill', 4.5, 'error bar, sold-out chip, leave button'],
  ['--danger-fill', '--bg', 3, 'error bar (its fill) against the page; the --danger-edge outline is decoration'],
  ['--warn', '--card', 4.5, 'waiting-page badge'],
  ['--focus', '--card', 3, 'focus ring on a card'],
  ['--focus', '--bg', 3, 'focus ring on the page'],
  ['--line-strong', '--card', 3, 'input / stepper / secondary button edge'],
  ['--seat-free-edge', '--map-bg', 3, 'free seat edge on the map'],
  ['--seat-off-edge', '--map-bg', 3, 'taken seat edge on the map'],
  ['--accent', '--map-bg', 3, 'chosen seat / chosen zone outline'],
  ['--seat-taken', '--map-bg', 3, 'seat just taken'],
  ['--zone-off', '--map-bg', 3, 'sold-out / closed zone against the map'],
  ['--zone-off-ink', '--zone-off', 4.5, 'name on a sold-out / closed zone'],
  ['--fg', '--accent-soft', 4.5, 'text on the chosen row / dev OTP'],
];

// the backoffice (apps/admin): a work tool, dense tables; same mint / sky family
const ADMIN_PAIRS = [
  ['--ink', '--bg', 4.5, 'body text on the page'],
  ['--ink', '--panel', 4.5, 'text on a card / table'],
  ['--ink', '--panel-2', 4.5, 'text on a tile / top-bar hover'],
  ['--muted', '--bg', 4.5, 'secondary text on the page'],
  ['--muted', '--panel', 4.5, 'secondary text, table headers'],
  ['--muted', '--panel-2', 4.5, 'tile labels'],
  ['--brand', '--panel', 4.5, 'links, active tab, counts'],
  ['--brand', '--panel-2', 4.5, 'active top-bar tab, menu item hover'],
  ['--brand', '--bg', 4.5, 'links on the page'],
  ['--brand-ink', '--brand', 4.5, 'primary button text, switch on'],
  ['--brand', '--panel', 3, 'primary button (its fill) against a card; the --brand-edge outline is decoration'],
  ['--sky', '--panel', 4.5, 'highlight text (sky)'],
  ['--ok-ink', '--ok-bg', 4.5, 'success flash, on-sale badge'],
  ['--err-ink', '--err-bg', 4.5, 'error flash, cancelled badge'],
  ['--err-ink', '--panel', 4.5, 'error text on a card'],
  ['--danger', '--panel', 4.5, 'warning text, danger outline button'],
  ['--danger-ink', '--danger', 4.5, 'danger button text'],
  ['--line-strong', '--panel', 3, 'input / select edge'],
  ['--line-strong', '--bg', 3, 'input edge on the page'],
];

let failed = 0;
function table(title, pairs, sets) {
  const rows = [];
  for (const [theme, t] of sets) {
    for (const [fg, bg, min, where] of pairs) {
      if (!t[fg] || !t[bg]) { rows.push(`| ${theme} | ${fg} | ${bg} | missing token | ${min} | FAIL | ${where} |`); failed++; continue; }
      const r = ratio(t[fg], t[bg]);
      const ok = r >= min;
      if (!ok) failed++;
      rows.push(`| ${theme} | ${fg} ${t[fg]} | ${bg} ${t[bg]} | ${r.toFixed(2)} | ${min} | ${ok ? 'pass' : 'FAIL'} | ${where} |`);
    }
  }
  console.log(`\n### ${title}\n`);
  console.log('| theme | foreground | background | ratio | min | result | used for |');
  console.log('|---|---|---|---|---|---|---|');
  for (const r of rows) console.log(r);
  return rows.length;
}

const web = themes(read('../../apps/web/src/style.css'), 'dark');
const admin = themes(read('../../apps/admin/src/style.css'), 'light');
let total = table('Buyer web + waiting page (apps/web, apps/waiting-page)', PAIRS, [['light', web.base], ['dark', web.over]]);
total += table('Backoffice (apps/admin)', ADMIN_PAIRS, [['light', admin.over], ['dark', admin.base]]);
console.log(`\n${total - failed} pass, ${failed} fail`);
process.exitCode = failed ? 1 : 0;
