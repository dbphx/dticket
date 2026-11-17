-- pruneActive (spec 06 §6.1 step 6): ZREMRANGEBYSCORE active -inf now, leader-gated.
-- KEYS: 1 leader, 2 active; ARGV: 1 leaderId. Reply: {'NOT_LEADER'} | {'OK', removed}
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return { 'NOT_LEADER' } end
return { 'OK', redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', int_str(now_ms())) }
