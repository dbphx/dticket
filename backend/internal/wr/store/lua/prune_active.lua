-- pruneActive (spec 06 §6.1 step 6): ZREMRANGEBYSCORE active -inf now, and the same on its companion
-- `carried` (sync_carried.lua), leader-gated.
-- KEYS: 1 leader, 2 active, 3 carried; ARGV: 1 leaderId. Reply: {'NOT_LEADER'} | {'OK', removed (from active)}
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return { 'NOT_LEADER' } end
local now = int_str(now_ms())
redis.call('ZREMRANGEBYSCORE', KEYS[3], '-inf', now)
return { 'OK', redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', now) }
