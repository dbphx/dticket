-- releaseReservation: end an uncommitted reservation without admitting (Task 9 settle):
-- 'USED_UP' when PG says the seq's admission is spent (released / expired), 'REVOKED' when revoked.
-- The reserved jti leaves `active` so it holds no maxActive slot. Same guard as rollback_admission.
-- KEYS: 1 e:{cid}, 2 active; ARGV: 1 jti, 2 status. Reply 1 = released, 0 = no-op.
local v = redis.call('HMGET', KEYS[1], 'status', 'jti', 'admJwt')
if v[2] ~= ARGV[1] or (v[3] and v[3] ~= '') then return 0 end
if v[1] ~= 'ADMITTED' and v[1] ~= 'REVOKED' then return 0 end
redis.call('ZREM', KEYS[2], ARGV[1])
redis.call('HSET', KEYS[1], 'status', ARGV[2], 'jti', '', 'admExp', '', 'admJwt', '')
touch(KEYS[1])
return 1
