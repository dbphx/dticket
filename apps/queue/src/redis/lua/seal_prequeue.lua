-- sealPrequeue (spec 06 §6.2 step 1), atomic and idempotent.
-- KEYS: 1 leader, 2 cfg, 3 pre, 4 pre:snap, 5 issued, 6 openSeal; ARGV: 1 leaderId
-- Reply: {'NOOP'} (already sealed; the block is in openSeal) | {'NOT_LEADER'} | {'BAD_STATE', state} | {'OK', base, size}
-- openSeal {base, size} is written in the same step, so a rerun of the job can learn the block.
-- OPENING without openSeal (job finished its cleanup but not the state, or Redis lost data and
-- recovery forced OPENING) seals again: whatever is in `pre` now gets a fresh block.
local state = redis.call('HGET', KEYS[2], 'state')
if state == 'OPENING' and redis.call('EXISTS', KEYS[6]) == 1 then return { 'NOOP' } end
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return { 'NOT_LEADER' } end
-- never move a running queue back to OPENING
if state ~= 'PREQUEUE' and state ~= 'OPENING' then return { 'BAD_STATE', state or '' } end

redis.call('HSET', KEYS[2], 'state', 'OPENING')
local m = redis.call('SCARD', KEYS[3])
-- from here every new join gets INCR issued, i.e. a number after the whole pre-queue block
local base = redis.call('INCRBY', KEYS[5], m) - m
if m > 0 then redis.call('RENAME', KEYS[3], KEYS[4]) end
redis.call('DEL', KEYS[6])
redis.call('HSET', KEYS[6], 'base', int_str(base), 'size', int_str(m))
return { 'OK', int_str(base), int_str(m) }
