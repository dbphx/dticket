-- syncCarried (spec 06 §6): the buyers already in the checkout without an admission ("carried": an order
-- PENDING_PAYMENT with an ACTIVE hold, made while the waiting room was off) count against maxActive like an
-- admission. They live in `active` as members carry:{orderId}, score = the hold's expiry (ms), so redeem's
-- ZCOUNT (step 10) and pruneActive treat them like admissions. The same members with the same scores are
-- also kept in the companion zset `carried`, so counters count them with one ZCOUNT and this script finds
-- the ones to remove without scanning `active`. Leader-gated; idempotent.
-- ARGV is the full desired set from PG: every carry: member it names is ZADDed to both (a score that is
-- already past is skipped: pruneActive would drop it anyway); every member of `carried` it does not name is
-- removed from both. Admission members (jtis) are never touched.
-- A carry: member in `active` but not in `carried` (written before `carried` existed) is never removed
-- here; it is bounded by its hold TTL (score) and pruneActive drops it.
-- KEYS: 1 leader, 2 active, 3 carried; ARGV: 1 leaderId, 2.. pairs (member, scoreMs)
-- Reply: {'NOT_LEADER'} | {'OK', added, removed}  (added: new in `active`; removed: left `carried` or `active`)
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local P = 'carry:'
local now = now_ms()
local want = {}
local added = 0
for i = 2, #ARGV - 1, 2 do
  local m, score = ARGV[i], tonumber(ARGV[i + 1])
  if string.sub(m, 1, #P) == P and score and score > now then
    want[m] = true
    local s = int_str(score)
    added = added + redis.call('ZADD', KEYS[2], s, m)
    redis.call('ZADD', KEYS[3], s, m)
  end
end
local removed = 0
for _, m in ipairs(redis.call('ZRANGE', KEYS[3], 0, -1)) do
  if not want[m] then
    local a = redis.call('ZREM', KEYS[2], m)
    local c = redis.call('ZREM', KEYS[3], m)
    removed = removed + math.max(a, c)
  end
end
return { 'OK', added, removed }
