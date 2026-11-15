-- openLock (spec 06 §6.2): ARGV[2] = 'renew' | 'release'. Compare-and-pexpire / compare-and-del.
-- KEYS: 1 openLock; ARGV: 1 holder id, 2 op, 3 ttlMs. Reply 1 = done, 0 = not the holder.
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
if ARGV[2] == 'release' then redis.call('DEL', KEYS[1]) else redis.call('PEXPIRE', KEYS[1], ARGV[3]) end
return 1
