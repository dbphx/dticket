-- writeCfg: leader-gated HSET of the cfg fields. version comes from PG; nothing else is bumped.
-- KEYS: 1 leader, 2 cfg; ARGV: 1 leaderId, 2.. field/value pairs. Reply 1 = written, 0 = not leader.
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('HSET', KEYS[2], unpack(ARGV, 2))
return 1
