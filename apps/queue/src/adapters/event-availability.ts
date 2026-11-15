import { readFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import { z } from 'zod';

/** One entry of `status.events` (spec 06 §7.1), from the availability of spec 01. */
export interface EventAvailability {
  eventId: string;
  slug: string;
  title: string;
  status: 'AVAILABLE' | 'LOW' | 'SOLD_OUT';
}

export interface EventAvailabilitySource {
  list(): Promise<EventAvailability[]>;
}

const schema = z.array(z.object({
  eventId: z.string(), slug: z.string(), title: z.string(), status: z.enum(['AVAILABLE', 'LOW', 'SOLD_OUT']),
}));

const CACHE_MS = 5_000;

/**
 * Mock source: reads a JSON array (default `tools/dev/events.json`), cached 5 s.
 * A missing or invalid file yields the last good list (or []), never an error.
 */
export class FileEventAvailability implements EventAvailabilitySource {
  private cache: { at: number; list: EventAvailability[] } | null = null;
  constructor(private readonly path: string, private readonly clock: () => number = Date.now) {}

  async list(): Promise<EventAvailability[]> {
    const now = this.clock();
    if (this.cache && now - this.cache.at < CACHE_MS) return this.cache.list;
    let list = this.cache?.list ?? [];
    try {
      list = schema.parse(JSON.parse(await readFile(this.path, 'utf8')));
    } catch {
      // keep the last good list
    }
    this.cache = { at: now, list };
    return list;
  }
}

/** `tools/dev/events.json` at the repo root (dev default for FileEventAvailability). */
export const DEV_EVENTS_PATH = fileURLToPath(new URL('../../../../tools/dev/events.json', import.meta.url));
