-- resumeSeal (spec 06 §6.2, fix round 1): Redis lost openSeal/pre:snap while PG still holds a RESERVED
-- batch. Re-snapshot the still-unnumbered pre-queue members WITHOUT touching issued: they go onto the
-- free numbers of that batch's block (block minus seqs already in PG), so they stay ahead of everyone
-- who joined during OPENING.
-- KEYS: 1 leader, 2 cfg, 3 pre, 4 pre:snap, 5 openSeal; ARGV: 1 leaderId, 2 base, 3 size
-- Reply: {'NOOP'} (openSeal exists) | {'NOT_LEADER'} | {'BAD_STATE', state} | {'OK', members}
if redis.call('EXISTS', KEYS[5]) == 1 then return { 'NOOP' } end
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local state = redis.call('HGET', KEYS[2], 'state')
if state ~= 'OPENING' then return { 'BAD_STATE', state or '' } end
if redis.call('EXISTS', KEYS[3]) == 1 then
  if redis.call('EXISTS', KEYS[4]) == 1 then
    redis.call('SUNIONSTORE', KEYS[4], KEYS[4], KEYS[3])
    redis.call('DEL', KEYS[3])
  else
    redis.call('RENAME', KEYS[3], KEYS[4])
  end
end
redis.call('HSET', KEYS[5], 'base', ARGV[2], 'size', ARGV[3], 'resume', '1')
return { 'OK', redis.call('SCARD', KEYS[4]) }
