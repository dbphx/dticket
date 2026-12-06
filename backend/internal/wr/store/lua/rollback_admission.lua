-- rollbackAdmission: undo a reservation whose INSERT failed or whose request died (spec 06 §7.3).
-- Only an UNCOMMITTED reservation (admJwt '') is undone: a stale rollback that arrives after the
-- reservation was committed (or settled from PG) must neither reset the entry nor drop its live jti
-- from `active`, or maxActive would over-admit.
-- KEYS: 1 e:{cid}, 2 active; ARGV: 1 jti. Reply 1 = rolled back, 0 = no-op.
local v = redis.call('HMGET', KEYS[1], 'status', 'jti', 'admJwt')
if v[1] ~= 'ADMITTED' or v[2] ~= ARGV[1] or (v[3] and v[3] ~= '') then return 0 end
redis.call('ZREM', KEYS[2], ARGV[1])
redis.call('HSET', KEYS[1], 'status', 'WAITING', 'jti', '', 'admExp', '', 'admJwt', '')
touch(KEYS[1])
line_add(KEYS[1], redis.call('HGET', KEYS[1], 'seq'))
return 1
