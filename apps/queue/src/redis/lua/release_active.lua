-- releaseActive (spec 06 §7.6): order.paid frees the customer's checkout slot. NOT leader-gated: it only
-- removes the customer's own jti from `active`, and only while e:{cid} still holds that jti (a newer
-- admission of the same customer is never touched). The entry itself is unchanged: the admission token
-- stays valid until it expires; only the maxActive slot is freed.
-- KEYS: 1 e:{cid}, 2 active; ARGV: 1 jti. Reply 1 = removed, 0 = no-op.
if redis.call('HGET', KEYS[1], 'jti') ~= ARGV[1] then return 0 end
return redis.call('ZREM', KEYS[2], ARGV[1])
