-- restoreEntries (spec 06 §9.1 step 2): e:{cid} from waiting_room_ticket, one lot.
-- Written when Redis has no entry or the PG row is newer (updatedAt, ms). Entries that end up PRE go
-- back into `pre`, unless the seal already holds them in pre:snap.
-- KEYS: 1 leader, 2 pre, 3 pre:snap
-- ARGV: 1 leaderId, 2 key prefix, 3.. tuples of (cid, updatedAtMs, seq, status, firstTryAt)
-- Reply: {'NOT_LEADER'} | {'OK', written}
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local n = 0
for i = 3, #ARGV, 5 do
  local cid = ARGV[i]
  local key = ARGV[2] .. 'e:' .. cid
  local pgAt = tonumber(ARGV[i + 1])
  if redis.call('EXISTS', key) == 0 or (tonumber(redis.call('HGET', key, 'updatedAt')) or 0) < pgAt then
    redis.call('DEL', key)
    redis.call('HSET', key, 'seq', ARGV[i + 2], 'status', ARGV[i + 3], 'firstTryAt', ARGV[i + 4], 'jti', '',
      'admExp', '', 'admJwt', '', 'holdsUsed', '0', 'updatedAt', ARGV[i + 1])
    redis.call('EXPIRE', key, ENTRY_TTL)
    n = n + 1
  end
  local st = redis.call('HMGET', key, 'status', 'seq')
  if st[1] == 'WAITING' then line_add(key, st[2]) end
  if redis.call('HGET', key, 'status') == 'PRE' and redis.call('SISMEMBER', KEYS[3], cid) == 0 then
    redis.call('SADD', KEYS[2], cid)
  end
end
return { 'OK', n }
