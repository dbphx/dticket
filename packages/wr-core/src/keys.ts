/**
 * Redis key names for one queue (spec 06 §5.3). Every key is prefixed `wr:${qid}:`.
 * Shared by apps/queue and packages/admission-guard so both address the same keys.
 */
export function wrKeys(qid: string) {
  const p = `wr:${qid}:`;
  return {
    prefix: p,
    cfg: `${p}cfg`,
    boot: `${p}boot`,
    issued: `${p}issued`,
    ceiling: `${p}ceiling`,
    serving: `${p}serving`,
    activeClock: `${p}activeClock`,
    passed: `${p}passed`,
    pre: `${p}pre`,
    preSnap: `${p}pre:snap`,
    entry: (cid: string) => `${p}e:${cid}`,
    active: `${p}active`,
    bucket1: `${p}bucket1`,
    bucket2: `${p}bucket2`,
    rvJti: (jti: string) => `${p}rv:${jti}`,
    rvCid: (cid: string) => `${p}rvc:${cid}`,
    stats: (sec: number) => `${p}stats:${sec}`,
    health: `${p}health`,
    leader: `${p}leader`,
    openLock: `${p}openLock`,
    /** HASH {base, size}: written by the seal (§6.2 step 1) so a rerun of the opening job can read the block. */
    openSeal: `${p}openSeal`,
    /** ZSET of recovery gaps (§5.5), member 'from:to', score from; advance.lua jumps them (§6.3). */
    gap: `${p}gap`,
    status: `${p}status`,
  } as const;
}

export type WrKeys = ReturnType<typeof wrKeys>;
