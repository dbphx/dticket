-- reserveOverflow (fix round 1): numbers for resumed pre-queue members that do not fit the free
-- numbers of the old block. Reserved once (stored in openSeal), so a rerun reuses the same block.
-- KEYS: 1 leader, 2 openSeal, 3 issued; ARGV: 1 leaderId, 2 n. Reply: {'NOT_LEADER'} | {'OK', base}
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local have = redis.call('HGET', KEYS[2], 'ovBase')
if have then return { 'OK', have } end
local n = tonumber(ARGV[2])
local base = redis.call('INCRBY', KEYS[3], n) - n
redis.call('HSET', KEYS[2], 'ovBase', int_str(base), 'ovSize', int_str(n))
return { 'OK', int_str(base) }
