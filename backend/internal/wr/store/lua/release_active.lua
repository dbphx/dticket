-- releaseActive (spec 06 §7.6): order.paid ENDS the paid admission (GO-API-106): the buyer who paid must join
-- the queue again to buy more. NOT leader-gated: it only touches the customer's own entry, its own jti in
-- `active` and rv:{jti}. Like POST /wr/v1/release (release_admission.lua), not a customer revocation: no rvc:{cid}.
--   * rv:{jti} for the admission's remaining lifetime (e:{cid}.admExp when the entry holds that jti, else the
--     caller's ttl from PG expires_at): the token is dead on the api guard (ADMISSION_INVALID, as admin revoke).
--   * only while e:{cid}.jti is that jti (a newer admission of the same customer is never touched): the jti
--     leaves `active` (the maxActive slot is free) and an ADMITTED entry becomes USED_UP (the queue page offers
--     "join again"; a later join gives a new number at the back). Any other status (REVOKED …) is kept.
-- PG (admission released_at + revoked_at) is written after this script, in the consumer's transaction.
-- KEYS: 1 e:{cid}, 2 active; ARGV: 1 jti, 2 fallback ttl ms (0 = none), 3 key prefix.
-- Reply 1 = the entry held that jti (ended), 0 = only rv:{jti} (if any ttl) was set.
local v = redis.call('HMGET', KEYS[1], 'status', 'jti', 'admExp')
local mine = v[2] == ARGV[1]
local ttl = tonumber(ARGV[2]) or 0
if mine and tonumber(v[3]) then ttl = tonumber(v[3]) - now_ms() end
if ttl > 0 then redis.call('SET', ARGV[3] .. 'rv:' .. ARGV[1], '1', 'PX', int_str(ttl)) end
if not mine then return 0 end
redis.call('ZREM', KEYS[2], ARGV[1])
if v[1] == 'ADMITTED' then
  redis.call('HSET', KEYS[1], 'status', 'USED_UP')
  touch(KEYS[1])
end
return 1
