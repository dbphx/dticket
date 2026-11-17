-- restoreRevocations (spec 06 §9.1 step 2): from waiting_room_revocation and admission.revoked_at.
-- KEYS: 1 leader, 2 pre, 3 active
-- ARGV: 1 leaderId, 2 key prefix, 3.. triples of (kind 'c' = customer | 'j' = jti, id, ttlMs)
-- 'c': rvc:{cid}, e.status = REVOKED, out of `pre`. 'j': rv:{jti}, out of `active`.
-- Reply: {'NOT_LEADER'} | {'OK'}
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
for i = 3, #ARGV, 3 do
  local id, ttl = ARGV[i + 1], tonumber(ARGV[i + 2])
  if ARGV[i] == 'c' then
    redis.call('SET', ARGV[2] .. 'rvc:' .. id, '1', 'PX', ttl)
    local key = ARGV[2] .. 'e:' .. id
    if redis.call('EXISTS', key) == 1 then
      redis.call('HSET', key, 'status', 'REVOKED')
      touch(key)
    end
    redis.call('SREM', KEYS[2], id)
  else
    if ttl > 0 then redis.call('SET', ARGV[2] .. 'rv:' .. id, '1', 'PX', ttl) end
    redis.call('ZREM', KEYS[3], id)
  end
end
return { 'OK' }
