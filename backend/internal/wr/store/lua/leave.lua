-- leave (spec 06 §7.5): PRE/WAITING → ABANDONED. seq is kept for stats but never handed back.
-- KEYS: 1 e:{cid}, 2 pre; ARGV: 1 cid, 2 key prefix. Reply 1 = abandoned, 0 = no-op.
local status = redis.call('HGET', KEYS[1], 'status')
if status ~= 'PRE' and status ~= 'WAITING' then return 0 end
redis.call('HSET', KEYS[1], 'status', 'ABANDONED')
touch(KEYS[1])
line_del(KEYS[1])
redis.call('SREM', KEYS[2], ARGV[1])
bump(ARGV[2], 'abandons', 1)
return 1
