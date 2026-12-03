// "Bé Tích", dticket's mascot: a paper ticket stub with side notches and a tear line, drawn as inline SVG so it
// takes the page's colours (CSS custom properties --m-*) and animates with CSS (style.css `.mascot`). Decorative
// only: always aria-hidden, the text next to it says what happened. Keep this file the same as
// apps/waiting-page/src/mascot.ts (the two apps share no package).

export type Pose = 'wait' | 'party' | 'sleepy' | 'sorry' | 'confused';

export const POSES: readonly Pose[] = ['wait', 'party', 'sleepy', 'sorry', 'confused'];

// the ticket body: rounded, a half-circle notch on each side, the tear line below the face
const BODY = 'M38 22H82A8 8 0 0 1 90 30V54A7 7 0 0 0 90 68V92A8 8 0 0 1 82 100H38A8 8 0 0 1 30 92V68A7 7 0 0 0 30 54V30A8 8 0 0 1 38 22Z';

const EYES: Record<Pose, string> = {
  wait: '<g class="m-eyes"><circle cx="50" cy="48" r="4"/><circle cx="70" cy="48" r="4"/><circle cx="51.5" cy="46.5" r="1.3" fill="#fff"/><circle cx="71.5" cy="46.5" r="1.3" fill="#fff"/></g>',
  party: '<path class="m-stroke" d="M45 49q5-6 10 0M65 49q5-6 10 0"/>',
  sleepy: '<path class="m-stroke" d="M45 49q5 4 10 0M65 49q5 4 10 0"/>',
  sorry: '<g class="m-eyes"><circle cx="50" cy="50" r="3.6"/><circle cx="70" cy="50" r="3.6"/></g><path class="m-stroke" d="M45 44l9-3.5M75 44l-9-3.5"/>',
  confused: '<g class="m-eyes"><circle cx="50" cy="49" r="4.6"/><circle cx="70" cy="49" r="2.8"/></g><path class="m-stroke" d="M44 40q6-4 11 0"/>',
};

const MOUTH: Record<Pose, string> = {
  wait: '<path class="m-stroke" d="M53 59q7 6 14 0"/>',
  party: '<path class="m-mouth" d="M51 57h18q-1 10-9 10t-9-10Z"/>',
  sleepy: '<ellipse class="m-mouth" cx="60" cy="61" rx="3" ry="3.5"/>',
  sorry: '<path class="m-stroke" d="M52 63q4-4 8 0t8 0"/>',
  confused: '<path class="m-stroke" d="M53 62q4-3 7 0t7-1"/>',
};

const ARMS: Record<Pose, string> = {
  wait: '<path class="m-stroke m-arm" d="M30 74q-8 4-9 12M90 74q8 4 9 12"/>',
  party: '<path class="m-stroke m-arm m-arm-l" d="M30 70q-10-6-12-18"/><path class="m-stroke m-arm m-arm-r" d="M90 70q10-6 12-18"/>',
  sleepy: '<path class="m-stroke m-arm" d="M30 76q-6 6-6 13M90 76q6 6 6 13"/>',
  sorry: '<path class="m-stroke m-arm" d="M30 74q4 10 16 12M90 74q-4 10-16 12"/>',
  confused: '<path class="m-stroke m-arm" d="M30 74q-8 4-9 12"/><path class="m-stroke m-arm" d="M90 72q10-4 8-16"/>',
};

const EXTRA: Record<Pose, string> = {
  wait: '',
  party: '<g class="m-confetti"><rect x="14" y="20" width="5" height="9" rx="1.5" transform="rotate(-20 16 24)"/><rect x="100" y="16" width="5" height="9" rx="1.5" transform="rotate(25 102 20)" class="m-c2"/><circle cx="24" cy="40" r="3" class="m-c2"/><circle cx="98" cy="38" r="3"/><rect x="56" y="5" width="5" height="9" rx="1.5" transform="rotate(10 58 9)" class="m-c2"/></g>',
  sleepy: '<g class="m-zz"><text x="88" y="24">z</text><text x="98" y="12" class="m-z2">z</text></g>',
  sorry: '<path class="m-drop" d="M86 34q4 6 0 9q-4-3 0-9Z"/>',
  confused: '<text class="m-q" x="92" y="22">?</text>',
};

/** The SVG markup for `pose` (decorative: aria-hidden, focusable=false). */
export function mascotSvg(pose: Pose): string {
  return `<svg class="mascot" data-pose="${pose}" viewBox="0 0 120 120" aria-hidden="true" focusable="false" xmlns="http://www.w3.org/2000/svg">`
    + `${EXTRA[pose]}<g class="m-fig"><path class="m-leg" d="M48 100v9M72 100v9"/>${ARMS[pose]}`
    + `<path class="m-body" d="${BODY}"/><path class="m-tear" d="M37 78H83"/>`
    + '<path class="m-stub" d="M44 87h18M44 92h10"/>'
    + '<ellipse class="m-cheek" cx="42" cy="58" rx="4" ry="2.6"/><ellipse class="m-cheek" cx="78" cy="58" rx="4" ry="2.6"/>'
    + `${EYES[pose]}${MOUTH[pose]}</g></svg>`;
}

/** A <span> holding the mascot in `pose` (replace its pose with setPose). */
export function mascotEl(doc: Document, pose: Pose, cls = ''): HTMLSpanElement {
  const s = doc.createElement('span');
  s.className = `mascot-wrap${cls ? ` ${cls}` : ''}`;
  s.setAttribute('aria-hidden', 'true');
  setPose(s, pose);
  return s;
}

/** Redraws the mascot in `wrap` only when the pose changes (a running animation is not restarted). */
export function setPose(wrap: HTMLElement, pose: Pose): void {
  if (wrap.dataset.pose === pose) return;
  wrap.dataset.pose = pose;
  wrap.innerHTML = mascotSvg(pose); // static markup from this module only, no outside text
}
