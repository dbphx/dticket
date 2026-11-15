-- seedSession: last step of resetForSession. Replace cfg as a whole and set a new boot.
-- KEYS: 1 leader, 2 cfg, 3 boot; ARGV: 1 leaderId, 2 boot value, 3.. cfg field/value pairs.
-- Reply 1 = written, 0 = not leader.
if not is_leader(KEYS[1], ARGV[1]) then return 0 end
redis.call('DEL', KEYS[2])
redis.call('HSET', KEYS[2], unpack(ARGV, 3))
redis.call('SET', KEYS[3], ARGV[2])
return 1
