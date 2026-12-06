-- restoreEntry: write a record rebuilt from PG after join returned NEED_PG_RESTORE.
-- Only when e:{cid} is still missing, so a record created meanwhile is never clobbered.
-- KEYS: 1 e:{cid}, 2 cfg, 3 pre; ARGV: 1 cid, 2.. field/value pairs. Reply 1 = written, 0 = existed.
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
redis.call('HSET', KEYS[1], unpack(ARGV, 2))
touch(KEYS[1])
local st = redis.call('HMGET', KEYS[1], 'status', 'seq')
if st[1] == 'WAITING' then line_add(KEYS[1], st[2]) end
-- a pre-queue member must be in the pre set or the seal (§6.2 step 1) would skip them
if redis.call('HGET', KEYS[1], 'status') == 'PRE' and redis.call('HGET', KEYS[2], 'state') == 'PREQUEUE' then
  redis.call('SADD', KEYS[3], ARGV[1])
end
return 1
