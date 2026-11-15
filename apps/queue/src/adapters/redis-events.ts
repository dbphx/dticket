// Spec 06 §9.1: ElastiCache failover/reboot notifications (SNS). In dev/test, Task 9's
// `POST /internal/redis-events` calls onEvent; Task 8 tests call it directly.
// A failover can drop the last few hundred ms of writes without losing a key, so every event
// sends the queue through recovery (reconcile with PG).

export interface RedisEvent {
  type: 'FAILOVER' | 'REBOOT';
  /** Wall-clock ms the event happened. */
  at: number;
}

/**
 * In-memory flag the recovery job reads (`pending()`) and clears when it finishes. Events that arrive
 * while recovery runs are not lost: `clear(upTo)` only clears what was seen when the run started.
 * The flag is per instance; a recovery interrupted by a leader change is still detected by the next
 * leader through `cfg.state = RECOVERING`.
 */
export class RedisEventSink {
  private seen = 0;
  private handled = 0;
  last: RedisEvent | null = null;

  onEvent(e: RedisEvent): void {
    this.seen++;
    this.last = e;
  }

  pending(): boolean {
    return this.seen > this.handled;
  }

  /** A marker for clear(): the events seen so far. */
  mark(): number {
    return this.seen;
  }

  clear(upTo: number = this.seen): void {
    this.handled = Math.max(this.handled, upTo);
  }
}
