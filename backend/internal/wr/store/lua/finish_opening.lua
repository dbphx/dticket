-- finishOpening (spec 06 §6.2 step 5): CAS OPENING → ACTIVE and bump gen, leader-gated.
-- (transition.lua refuses gen, so this has its own script.)
-- KEYS: 1 leader, 2 cfg; ARGV: 1 leaderId. Reply: {'NOT_LEADER'} | {'MISMATCH', state} | {'OK', gen}
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local cur = redis.call('HGET', KEYS[2], 'state')
if cur ~= 'OPENING' then return { 'MISMATCH', cur or '' } end
redis.call('HSET', KEYS[2], 'state', 'ACTIVE')
return { 'OK', redis.call('HINCRBY', KEYS[2], 'gen', 1) }
