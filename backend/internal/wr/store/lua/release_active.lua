-- releaseActive (spec 06 §7.6): order.paid. NOT leader-gated: it only touches the customer's own entry, its own
-- jti in `active` and rv:{jti}. Never rvc:{cid}: the customer is not revoked and may join again.
-- ARGV[4] = '1' (the order named this admission: payload.admissionJti) ENDS the paid admission (GO-API-106): the
-- buyer who paid must join the queue again to buy more. Like POST /wr/v1/release (release_admission.lua):
--   * rv:{jti} for the admission's remaining lifetime (e:{cid}.admExp when the entry holds that jti, else the
--     caller's ttl from PG expires_at): the token is dead on the api guard (ADMISSION_INVALID, as admin revoke).
--   * only while e:{cid}.jti is that jti (a newer admission of the same customer is never touched): the jti
--     leaves `active` (the maxActive slot is free) and an ADMITTED entry becomes USED_UP (the queue page offers
--     "join again"; a later join gives a new number at the back). Any other status (REVOKED …) is kept.
-- ARGV[4] = '0' (no admissionJti: the customer match in `main`, e.g. a carried order made while the room was off,
-- paid after the buyer queued and got a fresh admission) only frees the slot, as before GO-API-106: ZREM while
-- e:{cid}.jti is that jti; no rv:{jti}, the entry and its token are kept.
-- PG (released_at, + revoked_at when ended) is written after this script, in the consumer's transaction.
-- KEYS: 1 e:{cid}, 2 active; ARGV: 1 jti, 2 fallback ttl ms (0 = none), 3 key prefix, 4 '1' end | '0' slot only.
-- Reply 1 = the entry held that jti, 0 = it did not (with end: only rv:{jti}, if any ttl, was set).
local v = redis.call('HMGET', KEYS[1], 'status', 'jti', 'admExp')
local mine = v[2] == ARGV[1]
if ARGV[4] ~= '1' then
  if not mine then return 0 end
  redis.call('ZREM', KEYS[2], ARGV[1])
  return 1
end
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
