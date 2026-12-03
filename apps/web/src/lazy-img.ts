// Cover images that load only when they are about to be seen. Native loading="lazy" starts fetching
// several screens ahead (Chrome: up to ~3000 px), so a short list downloads every cover at once; here an
// IntersectionObserver starts the download once the image is within NEAR px of the viewport, in both
// directions (the horizontal rails too). Without IntersectionObserver the image loads at once.
const NEAR = '200px';

type Observe = (img: HTMLImageElement) => void;

function start(img: HTMLImageElement): void {
  const { src, srcset } = img.dataset;
  if (srcset) img.srcset = srcset;
  if (src) img.src = src;
  delete img.dataset.src;
  delete img.dataset.srcset;
  const done = (): void => img.classList.add('loaded');
  if (img.complete && img.naturalWidth > 0) done();
  else {
    img.addEventListener('load', done, { once: true });
    img.addEventListener('error', done, { once: true }); // stop the placeholder shimmer; alt is empty (decorative)
  }
}

let shared: Observe | null = null;

function observer(): Observe {
  if (shared) return shared;
  if (typeof IntersectionObserver === 'undefined') return (shared = start);
  const io = new IntersectionObserver((entries) => {
    for (const e of entries) {
      if (!e.isIntersecting) continue;
      io.unobserve(e.target);
      start(e.target as HTMLImageElement);
    }
  }, { rootMargin: NEAR });
  return (shared = (img) => io.observe(img));
}

/** An <img> whose src / srcset are set when it comes near the viewport. width / height keep its box, so nothing jumps. */
export function lazyImg(o: { src: string; srcset?: string | null; sizes: string; cls: string; width: number; height: number }): HTMLImageElement {
  const img = document.createElement('img');
  img.className = `${o.cls} lazy`;
  img.alt = '';
  img.decoding = 'async';
  img.width = o.width;
  img.height = o.height;
  img.sizes = o.sizes;
  img.dataset.src = o.src;
  if (o.srcset) img.dataset.srcset = o.srcset;
  observer()(img);
  return img;
}

/** Test hook: forget the shared observer. */
export function resetLazyImg(): void { shared = null; }
