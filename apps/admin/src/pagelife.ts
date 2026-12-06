// What the current page keeps running (the waiting room's / check-in's live poll), owned by one render at a time.
// Every render takes a generation from begin(); when it later hands over its poller's stop with claim(), a render
// that a newer one has replaced meanwhile (a language switch, another hash, a reload) stops its own poller at once
// instead of taking the slot, so an old poller never outlives the page that started it.

export interface PageLife {
  /** Stops what the current page runs and starts a new generation; the render keeps the number. */
  begin(): number;
  /** The render of generation `gen` hands over its stop: kept while it is current, run at once when stale. */
  claim(gen: number, stop: () => void): void;
}

export function pageLife(): PageLife {
  let gen = 0;
  let stop: (() => void) | null = null;
  return {
    begin() {
      const s = stop;
      stop = null;
      s?.();
      return ++gen;
    },
    claim(g, s) {
      if (g !== gen) { s(); return; }
      stop?.();
      stop = s;
    },
  };
}
