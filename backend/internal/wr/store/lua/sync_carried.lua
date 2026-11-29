-- syncCarried (spec 06 §6): the buyers already in the checkout without an admission ("carried": an order
-- PENDING_PAYMENT with an ACTIVE hold, made while the waiting room was off) count against maxActive like an
-- admission. They live in `active` as members carry:{orderId}, score = the hold's expiry (ms), so redeem's
-- ZCOUNT (step 10) and pruneActive treat them like admissions. Leader-gated; idempotent.
-- ARGV is the full desired set from PG: every carry: member it names is ZADDed with its score (a score that
-- is already past is skipped: pruneActive would drop it anyway), every carry: member it does not name is
-- removed. Members without the carry: prefix (admission jtis) are never touched.
-- `active` holds at most maxActive admissions + the carried, so the ZRANGE scan stays small.
-- KEYS: 1 leader, 2 active; ARGV: 1 leaderId, 2.. pairs (member, scoreMs)
-- Reply: {'NOT_LEADER'} | {'OK', added, removed}
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local P = 'carry:'
local function carried(m) return string.sub(m, 1, #P) == P end
local now = now_ms()
local want = {}
local added = 0
for i = 2, #ARGV - 1, 2 do
  local m, score = ARGV[i], tonumber(ARGV[i + 1])
  if carried(m) and score and score > now then
    want[m] = true
    added = added + redis.call('ZADD', KEYS[2], int_str(score), m)
  end
end
local removed = 0
for _, m in ipairs(redis.call('ZRANGE', KEYS[2], 0, -1)) do
  if carried(m) and not want[m] then
    removed = removed + redis.call('ZREM', KEYS[2], m)
  end
end
return { 'OK', added, removed }
