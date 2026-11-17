-- settleAdmission (spec 06 §7.3, Task 9 fix): give a reservation the admission PG actually holds.
-- Used when the JWT was never committed (crash / commit failure) or the INSERT outcome was ambiguous:
-- the PG row is the truth, so e:{cid} takes its jti/exp/token; `active` swaps the reserved jti for it.
-- Not leader-gated: it only touches the caller's own entry, and only while it still holds `oldJti`.
-- KEYS: 1 e:{cid}, 2 active; ARGV: 1 oldJti (the reservation), 2 jti, 3 exp ms, 4 admJwt.
-- Reply 1 = settled, 0 = the entry no longer holds that reservation.
local v = redis.call('HMGET', KEYS[1], 'status', 'jti')
if v[1] ~= 'ADMITTED' or v[2] ~= ARGV[1] then return 0 end
if ARGV[1] ~= ARGV[2] then redis.call('ZREM', KEYS[2], ARGV[1]) end
redis.call('ZADD', KEYS[2], ARGV[3], ARGV[2])
redis.call('HSET', KEYS[1], 'jti', ARGV[2], 'admExp', ARGV[3], 'admJwt', ARGV[4])
touch(KEYS[1])
return 1
