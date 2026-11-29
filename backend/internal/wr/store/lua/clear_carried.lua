-- clearCarried (spec 06 §6): the session has ENDED; its carried buyers leave `active` and `carried`
-- (members of `carried`, so no scan of `active`). Admission members are never touched. Leader-gated;
-- idempotent.
-- KEYS: 1 leader, 2 active, 3 carried; ARGV: 1 leaderId. Reply: {'NOT_LEADER'} | {'OK', removed}
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local removed = 0
for _, m in ipairs(redis.call('ZRANGE', KEYS[3], 0, -1)) do
  removed = removed + redis.call('ZREM', KEYS[2], m)
end
redis.call('DEL', KEYS[3])
return { 'OK', removed }
