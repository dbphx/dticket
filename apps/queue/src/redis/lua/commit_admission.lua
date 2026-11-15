-- commitAdmission: store the signed JWT on the reserved admission (spec 06 §7.3, after the INSERT).
-- KEYS: 1 e:{cid}; ARGV: 1 jti, 2 admJwt. Reply 1 = stored, 0 = admission no longer current.
local v = redis.call('HMGET', KEYS[1], 'status', 'jti')
if v[1] ~= 'ADMITTED' or v[2] ~= ARGV[1] then return 0 end
redis.call('HSET', KEYS[1], 'admJwt', ARGV[2])
touch(KEYS[1])
return 1
