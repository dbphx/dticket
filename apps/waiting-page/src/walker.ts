// Bé Tích on the queue progress bar (GO-API-138): the mascot of mascot.ts stands on the bar where the bar ends and
// walks along it like a little GIF, drawn as inline SVG and moved by CSS only (style.css `.walker`): no image
// request, the page's colours in light and dark, no JS animation loop. Decorative: aria-hidden, the progressbar
// keeps its role and value; the bubble repeats what the headline already says.
import { mascotSvg as drawMascot, type Pose } from './mascot.js';
import type { ViewModel } from './view.js';

/** far: walking, blinking · near: running, blushing, "Sắp tới lượt!" · admitted: jump + confetti · paused: asleep. */
export type Walk = 'far' | 'near' | 'admitted' | 'paused';

/** "Near the turn": the last 10 % of the bar … */
export const NEAR_PROGRESS = 0.9;
/** … or this few people ahead (a late number on a long queue never gets past 90 % until the very end). */
export const NEAR_POSITION = 10;

/** Where the bar ends, in whole percent (0–100); missing or broken numbers give 0, never NaN. */
export function walkPercent(progress: number | null | undefined): number {
  if (typeof progress !== 'number' || !Number.isFinite(progress)) return 0;
  return Math.round(Math.min(1, Math.max(0, progress)) * 100);
}

/** The walker's state for a screen; null when the bar is not shown. */
export function walkState(vm: Pick<ViewModel, 'kind' | 'progress' | 'position' | 'held'>): Walk | null {
  if (vm.progress === null) return null;
  switch (vm.kind) {
    case 'CALLED': return vm.held ? 'near' : 'admitted'; // held for a place: almost, not in yet (GO-API-142)
    case 'ADMITTED': return 'admitted';
    case 'PAUSED': return 'paused'; // the organiser's pause and the queue's own technical hard pause (GO-API-136)
    case 'WAITING': {
      const pos = vm.position;
      const near = (Number.isFinite(vm.progress) && vm.progress >= NEAR_PROGRESS)
        || (typeof pos === 'number' && Number.isFinite(pos) && pos > 0 && pos <= NEAR_POSITION);
      return near ? 'near' : 'far';
    }
    default: return null;
  }
}

const POSE_OF: Record<Walk, Pose> = { far: 'wait', near: 'wait', admitted: 'party', paused: 'sleepy' };

// pieces of mascot.ts's drawing that the walker animates on their own: the two legs step in turn, the sprout sways
const LEGS = '<path class="m-leg" d="M48 100v9M72 100v9"/>';
const LEGS_SPLIT = '<path class="m-leg m-leg-l" d="M48 100v9"/><path class="m-leg m-leg-r" d="M72 100v9"/>';
const SPROUT = '<path class="m-stroke" d="M60 22v-7"/><path class="m-leaf" d="M60 16q-11 1-13-8q10-1 13 8Z"/><path class="m-leaf" d="M60 16q9-2 12-10q-10-1-12 10Z"/>';
/** A night cap over the sprout, its tip drooping to the right with a pom-pom (paused). */
const CAP = '<g class="m-cap"><path class="m-cap-cone" d="M40 27C41 12 58 4 75 8C88 11 96 19 99 29L82 25C68 21 53 22 40 27Z"/>'
  + '<path class="m-cap-band" d="M39 27Q60 19 82 25"/><circle class="m-cap-pom" cx="100" cy="30" r="5.5"/></g>';

/**
 * Past this percent the bubble sits left of the walker. Halfway gives the bubble the most room on either side;
 * where even that is too narrow (320 px, the wider EN text) it wraps to fit (style.css `.walker-bubble`).
 */
export const BUBBLE_FLIP = 50;

/** The mascot SVG for `walk`: mascot.ts's art with the legs split, the sprout grouped and (paused) a night cap. */
export function walkerSvg(walk: Walk, mascotSvg: (pose: Pose) => string = drawMascot): string {
  const svg = mascotSvg(POSE_OF[walk]);
  // mascot.ts drew differently: the plain mascot (standing, no cap) rather than a broken page; the tests fail loudly
  if (!svg.includes(LEGS) || !svg.includes(SPROUT)) return svg;
  const parts = svg.replace(LEGS, LEGS_SPLIT).replace(SPROUT, `<g class="m-sprout">${SPROUT}</g>`);
  return walk === 'paused' ? parts.replace(/<\/g><\/svg>$/, `${CAP}</g></svg>`) : parts;
}

export interface Walker {
  /** The element placed in the progress track. */
  root: HTMLElement;
  /** Shows `walk` at `pct` % of the bar (null hides it); the SVG is redrawn only when the state changes. */
  set(walk: Walk | null, pct: number): void;
}

/** The walker, its bubble saying `almost` ("Sắp tới lượt!"). Static markup from this module only. */
export function walker(doc: Document, almost: string): Walker {
  const root = doc.createElement('div');
  root.className = 'walker-track';
  root.setAttribute('aria-hidden', 'true');
  const pos = doc.createElement('div');
  pos.className = 'walker-pos';
  const fig = doc.createElement('div');
  fig.className = 'walker';
  const art = doc.createElement('span');
  art.className = 'walker-art';
  const bubble = doc.createElement('span');
  bubble.className = 'walker-bubble';
  bubble.textContent = almost;
  fig.append(art, bubble);
  pos.append(fig);
  root.append(pos);
  root.hidden = true;
  return {
    root,
    set(walk, pct) {
      root.hidden = walk === null;
      if (walk === null) return;
      const p = walkPercent(pct / 100);
      root.style.setProperty('--walk-p', String(p));
      fig.dataset.side = p > BUBBLE_FLIP ? 'left' : 'right'; // the bubble goes where there is room
      if (fig.dataset.walk !== walk) {
        fig.dataset.walk = walk;
        art.innerHTML = walkerSvg(walk);
      }
    },
  };
}

/**
 * Pauses the walker's (and the bar's) CSS animations while the tab is hidden: the page stays open for long
 * stretches at peak. Returns the class toggler (tests).
 */
export function pauseWhenHidden(doc: Document): () => void {
  const sync = () => doc.documentElement.classList.toggle('doc-hidden', doc.hidden);
  doc.addEventListener('visibilitychange', sync);
  sync();
  return sync;
}
