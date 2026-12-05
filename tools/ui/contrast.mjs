// WCAG contrast of every text / background (and UI / background) token pair the buyer pages use, light and dark.
// Reads the colour tokens from apps/web/src/style.css (the shared block is the waiting page's too).
//   node tools/ui/contrast.mjs        prints the table; exits 1 when a pair is under its minimum
import { readFileSync } from 'node:fs';

const css = readFileSync(new URL('../../apps/web/src/style.css', import.meta.url), 'utf8');

/** Token values of one theme: every `--name: #rrggbb` of the :root blocks outside (light) or inside (dark) the dark media query. */
function themes() {
  const light = {}, dark = {};
  const re = /@media \(prefers-color-scheme: dark\) \{\s*:root \{([^}]*)\}\s*\}|:root \{([^}]*)\}/g;
  for (const m of css.matchAll(re)) {
    const into = m[1] !== undefined ? dark : light;
    for (const t of (m[1] ?? m[2]).matchAll(/(--[a-z0-9-]+):\s*(#[0-9a-fA-F]{6})/g)) into[t[1]] = t[2].toLowerCase();
  }
  return { light, dark: { ...light, ...dark } };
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
  ['--muted', '--bg-glow', 4.5, 'secondary text on the page glow (peach)'],
  ['--muted', '--bg-glow-2', 4.5, 'secondary text on the page glow (lavender)'],
  ['--muted', '--violet-soft', 4.5, 'hint text on the hot panel / tabs'],
  ['--fg', '--violet-soft', 4.5, 'text on the hold / timer / message panels'],
  ['--accent-ink', '--accent', 4.5, 'button text on the button gradient (start)'],
  ['--accent-ink', '--accent-2', 4.5, 'button text on the button gradient (end); hero, date chip, ticket stub'],
  ['--accent-ink', '--violet', 4.5, '"hot" chip (gradient start), avatar'],
  ['--accent', '--card', 4.5, 'prices, eyebrow, zone price on a card'],
  ['--accent', '--bg', 4.5, 'logo "D", prices on the page'],
  ['--accent', '--accent-soft', 4.5, 'price chip, badge'],
  ['--violet', '--card', 4.5, 'links, show time, tabs'],
  ['--violet', '--bg', 4.5, 'links on the page'],
  ['--violet', '--violet-soft', 4.5, '"Sắp diễn ra" chip, hot heading on its panel'],
  ['--violet', '--board', 4.5, 'tab text / board highlights'],
  ['--ok', '--card', 4.5, 'ticket status "valid"'],
  ['--ok', '--ok-soft', 4.5, '"Đang bán" chip'],
  ['--ok', '--board', 4.5, 'order status on the board'],
  ['--board-ink', '--board', 4.5, 'board label'],
  ['--led', '--board', 3, 'board digits (large mono)'],
  ['--stub-ink', '--stub', 4.5, 'your number on the stub'],
  ['--danger', '--card', 4.5, 'inline error text'],
  ['--danger', '--bg', 4.5, 'inline error text on the page'],
  ['--danger-ink', '--danger-fill', 4.5, 'error bar, sold-out chip, leave button'],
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

const { light, dark } = themes();
let failed = 0;
const rows = [];
for (const [theme, t] of [['light', light], ['dark', dark]]) {
  for (const [fg, bg, min, where] of PAIRS) {
    if (!t[fg] || !t[bg]) { rows.push(`| ${theme} | ${fg} | ${bg} | missing token | ${min} | FAIL | ${where} |`); failed++; continue; }
    const r = ratio(t[fg], t[bg]);
    const ok = r >= min;
    if (!ok) failed++;
    rows.push(`| ${theme} | ${fg} ${t[fg]} | ${bg} ${t[bg]} | ${r.toFixed(2)} | ${min} | ${ok ? 'pass' : 'FAIL'} | ${where} |`);
  }
}
console.log('| theme | foreground | background | ratio | min | result | used for |');
console.log('|---|---|---|---|---|---|---|');
for (const r of rows) console.log(r);
console.log(`\n${rows.length - failed} pass, ${failed} fail`);
process.exitCode = failed ? 1 : 0;
