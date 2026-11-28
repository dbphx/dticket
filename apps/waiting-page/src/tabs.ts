// One tab polls (spec 06 §9.2 "Nhiều tab"; ruling 5): leader election over the queue's
// BroadcastChannel ('dt-wr' for main, 'dt-wr:<qid>' for an event's queue).
// The leader announces itself every 1 s; a follower that hears nothing for 3 s takes over. Two tabs that
// both think they lead (started together, or a partition healed) settle on the smaller id.

export const HEARTBEAT_MS = 1_000;
export const TAKEOVER_AFTER_MS = 3_000;

export interface ChannelLike {
  postMessage(data: unknown): void;
  addEventListener(type: 'message', fn: (e: MessageEvent) => void): void;
  removeEventListener(type: 'message', fn: (e: MessageEvent) => void): void;
}

export type TabMsg =
  | { t: 'hb'; id: string }
  | { t: 'bye'; id: string }
  | { t: 'hello'; id: string }
  /** `src`: the event the sender asks status for ('' or absent: none). */
  | { t: 'status'; id: string; s: unknown; at: number; src?: string }
  | { t: 'status-error'; id: string; at: number };

export function isTabMsg(d: unknown): d is TabMsg {
  return !!d && typeof d === 'object' && typeof (d as { t?: unknown }).t === 'string' && typeof (d as { id?: unknown }).id === 'string';
}

export function randomId(random: () => number = Math.random): string {
  return `${Date.now().toString(36)}-${Math.floor(random() * 2 ** 48).toString(36)}`;
}

export class TabLeader {
  readonly id: string;
  private leader = false;
  private lastHeardAt: number;
  private timer: ReturnType<typeof setInterval> | null = null;
  private readonly onMsg = (e: MessageEvent) => this.handle(e.data);

  constructor(
    private readonly channel: ChannelLike,
    private readonly onChange: (leader: boolean) => void,
    private readonly opts: { now?: () => number; random?: () => number; onMessage?: (m: TabMsg) => void } = {},
  ) {
    this.id = randomId(opts.random);
    this.lastHeardAt = this.now();
  }

  private now(): number {
    return (this.opts.now ?? Date.now)();
  }

  isLeader(): boolean {
    return this.leader;
  }

  start(): void {
    if (this.timer) return;
    this.channel.addEventListener('message', this.onMsg);
    this.lastHeardAt = this.now();
    this.timer = setInterval(() => this.beat(), HEARTBEAT_MS);
  }

  /** Graceful stop (pagehide): followers take over at their next beat instead of after 3 s. */
  stop(): void {
    if (this.timer) clearInterval(this.timer);
    this.timer = null;
    this.channel.removeEventListener('message', this.onMsg);
    if (this.leader) this.post({ t: 'bye', id: this.id });
    this.setLeader(false);
  }

  post(m: TabMsg): void {
    try {
      this.channel.postMessage(m);
    } catch {
      // a closed channel: nothing to tell anyone
    }
  }

  private beat(): void {
    if (this.leader) {
      this.post({ t: 'hb', id: this.id });
    } else if (this.now() - this.lastHeardAt >= TAKEOVER_AFTER_MS) {
      this.setLeader(true);
      this.post({ t: 'hb', id: this.id });
    }
  }

  private handle(d: unknown): void {
    if (!isTabMsg(d) || d.id === this.id) return;
    if (d.t === 'hb' || d.t === 'status' || d.t === 'status-error') {
      this.lastHeardAt = this.now();
      if (d.t === 'hb' && this.leader && d.id < this.id) this.setLeader(false);
    } else if (d.t === 'bye') {
      this.lastHeardAt = -Infinity;
    }
    this.opts.onMessage?.(d);
  }

  private setLeader(v: boolean): void {
    if (this.leader === v) return;
    this.leader = v;
    this.onChange(v);
  }
}
