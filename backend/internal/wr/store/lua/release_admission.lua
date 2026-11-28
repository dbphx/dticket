-- releaseAdmission (Task 10, POST /wr/v1/release): the buyer leaves the checkout and gives the place back.
-- NOT leader-gated: it only touches the customer's own entry and its own jti in `active`.
-- Only while e:{cid} is ADMITTED with that committed jti (admJwt set): the jti leaves `active` (the place is
-- free for the next number at once), rv:{jti} is set for the admission's remaining lifetime (the token is
-- dead on the api guard) and the entry becomes USED_UP (a later join gives a new number at the back).
-- Not a customer revocation: no rvc:{cid}. PG (admission released_at + revoked_at) is written first.
-- KEYS: 1 e:{cid}, 2 active; ARGV: 1 jti, 2 key prefix. Reply 1 = released, 0 = no-op.
local v = redis.call('HMGET', KEYS[1], 'status', 'jti', 'admExp', 'admJwt')
if v[1] ~= 'ADMITTED' or v[2] ~= ARGV[1] or not v[4] or v[4] == '' then return 0 end
redis.call('ZREM', KEYS[2], ARGV[1])
local ttl = (tonumber(v[3]) or 0) - now_ms()
if ttl > 0 then redis.call('SET', ARGV[2] .. 'rv:' .. ARGV[1], '1', 'PX', int_str(ttl)) end
redis.call('HSET', KEYS[1], 'status', 'USED_UP')
touch(KEYS[1])
return 1
