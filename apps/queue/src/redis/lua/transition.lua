-- transition: leader-gated compare-and-set of cfg.state (§4.2), plus optional extra fields.
-- KEYS: 1 leader, 2 cfg; ARGV: 1 leaderId, 2 from, 3 to, 4.. extra field/value pairs (no state/gen/epoch)
-- Reply: {'NOT_LEADER'} | {'MISMATCH', current} | {'OK'}
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return { 'NOT_LEADER' } end
local cur = redis.call('HGET', KEYS[2], 'state')
if cur ~= ARGV[2] then return { 'MISMATCH', cur or '' } end
redis.call('HSET', KEYS[2], 'state', ARGV[3])
if #ARGV > 3 then redis.call('HSET', KEYS[2], unpack(ARGV, 4)) end
return { 'OK' }
