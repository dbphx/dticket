-- renewLeader: compare-and-pexpire (spec 06 §6.1 step 1).
-- KEYS: 1 leader; ARGV: 1 id, 2 ttlMs. Reply 1 = renewed, 0 = not the holder.
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return 1
