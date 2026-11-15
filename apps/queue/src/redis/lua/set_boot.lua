-- setBoot (spec 06 §9.1 step 3): leader-gated SET of a new boot id.
-- KEYS: 1 leader, 2 boot; ARGV: 1 leaderId, 2 value. Reply 1 = written, 0 = not leader.
if not is_leader(KEYS[1], ARGV[1]) then return 0 end
redis.call('SET', KEYS[2], ARGV[2])
return 1
