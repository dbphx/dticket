-- pruneLine (GO-API-142, spec 06 §7.3 step 10a): leader-gated, once per controller tick. Looks at the lowest
-- `limit` members of line that are already called (score <= serving) and removes the dead ones (line_alive,
-- common.lua), so redeem's fast path (ZCOUNT below seq < free) does not see no-shows piled up below the
-- live waiters, and its 200-member scan never has to dig through them.
-- KEYS: 1 leader, 2 line, 3 door, 4 passed, 5 serving, 6 activeClock
-- ARGV: 1 leaderId, 2 key prefix, 3 lineLiveMs, 4 limit. Reply: {'NOT_LEADER'} | {'OK', removed}
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local serving = tonumber(redis.call('GET', KEYS[5]) or '0')
local clock = tonumber(redis.call('GET', KEYS[6]) or '0')
local now = now_ms()
local lineLive = tonumber(ARGV[3])
local m = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', int_str(serving), 'WITHSCORES', 'LIMIT', 0, tonumber(ARGV[4]))
local removed = 0
for i = 1, #m, 2 do
  if not line_alive(ARGV[2], m[i], tonumber(m[i + 1]), serving, clock, now, lineLive, KEYS[3], KEYS[4]) then
    redis.call('ZREM', KEYS[2], m[i])
    removed = removed + 1
  end
end
return { 'OK', removed }
