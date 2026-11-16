-- revokeCustomer (spec 06 §7.7 revoke, Redis half). NOT leader-gated: it only touches the customer's own
-- keys (and `active`/`pre` membership of that customer), never cfg/counters, so an admin on queue-http can
-- apply it at once. PG (waiting_room_revocation, admission.revoked_at) is written first.
-- KEYS: 1 e:{cid}, 2 rvc:{cid}, 3 active, 4 pre
-- ARGV: 1 cid, 2 rvc ttl ms, 3 key prefix, 4.. pairs (jti, ttlMs) of the customer's live admissions in PG
-- Effects: rvc:{cid} (PX ttl); e.status = REVOKED (only if the entry exists); the entry's own jti and every
-- given jti leave `active` and get rv:{jti} for the admission's remaining lifetime; cid leaves `pre`.
-- Reply: number of rv:{jti} keys set.
local now = now_ms()
redis.call('SET', KEYS[2], '1', 'PX', ARGV[2])
redis.call('SREM', KEYS[4], ARGV[1])
local n = 0
local function revoke_jti(jti, ttl)
  if jti == nil or jti == '' then return end
  redis.call('ZREM', KEYS[3], jti)
  if ttl and ttl > 0 then
    redis.call('SET', ARGV[3] .. 'rv:' .. jti, '1', 'PX', int_str(ttl))
    n = n + 1
  end
end
local e = read_entry(KEYS[1])
if e then
  local exp = tonumber(e.admExp)
  revoke_jti(e.jti, exp and (exp - now) or 0)
  redis.call('HSET', KEYS[1], 'status', 'REVOKED')
  touch(KEYS[1])
end
for i = 4, #ARGV, 2 do
  revoke_jti(ARGV[i], tonumber(ARGV[i + 1]))
end
return n
