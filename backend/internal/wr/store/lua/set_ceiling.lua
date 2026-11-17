-- setCeiling (spec 06 §5.5): raise-only, leader-gated. The caller has already written PG.
-- KEYS: 1 leader, 2 ceiling; ARGV: 1 leaderId, 2 value. Reply: {'NOT_LEADER'} | {'OK', ceiling}
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return { 'NOT_LEADER' } end
local cur = tonumber(redis.call('GET', KEYS[2]) or '-1')
local v = tonumber(ARGV[2])
if v > cur then
  redis.call('SET', KEYS[2], ARGV[2])
  cur = v
end
return { 'OK', int_str(cur) }
