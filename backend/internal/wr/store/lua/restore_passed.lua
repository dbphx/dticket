-- restorePassed (spec 06 §9.1 step 2): rebuild `passed` from waiting_room_serving_log.
-- KEYS: 1 leader, 2 passed; ARGV: 1 leaderId, 2.. member (zero-padded activeClock, as advance.lua), score pairs.
-- Reply 1 = written, 0 = not leader.
if not is_leader(KEYS[1], ARGV[1]) then return 0 end
for i = 2, #ARGV, 2 do redis.call('ZADD', KEYS[2], ARGV[i + 1], ARGV[i]) end
return 1
