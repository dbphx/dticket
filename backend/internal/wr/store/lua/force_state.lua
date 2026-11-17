-- forceState (spec 06 §9.1 steps 1 and 3): set cfg.state whatever it is now and bump gen.
-- Only recovery uses it (it does not know the from-state). Leader-gated; never creates a cfg.
-- KEYS: 1 leader, 2 cfg; ARGV: 1 leaderId, 2 state. Reply: {'NOT_LEADER'} | {'NO_CFG'} | {'OK', gen}
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
if redis.call('EXISTS', KEYS[2]) == 0 then return { 'NO_CFG' } end
redis.call('HSET', KEYS[2], 'state', ARGV[2])
return { 'OK', redis.call('HINCRBY', KEYS[2], 'gen', 1) }
