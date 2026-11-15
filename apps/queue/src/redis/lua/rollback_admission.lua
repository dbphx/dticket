-- rollbackAdmission: undo a reservation when the PG insert failed (spec 06 §7.3).
-- KEYS: 1 e:{cid}, 2 active; ARGV: 1 jti. Reply 1 = entry reset, 0 = only ZREM.
redis.call('ZREM', KEYS[2], ARGV[1])
local v = redis.call('HMGET', KEYS[1], 'status', 'jti')
if v[1] ~= 'ADMITTED' or v[2] ~= ARGV[1] then return 0 end
redis.call('HSET', KEYS[1], 'status', 'WAITING', 'jti', '', 'admExp', '', 'admJwt', '')
touch(KEYS[1])
return 1
