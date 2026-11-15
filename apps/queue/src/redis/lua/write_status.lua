-- writeStatus (spec 06 §6.1 step 9): leader-gated SET of the prebuilt /status JSON.
-- KEYS: 1 leader, 2 status; ARGV: 1 leaderId, 2 json. Reply 1 = written, 0 = not leader.
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('SET', KEYS[2], ARGV[2])
return 1
