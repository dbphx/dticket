-- restoreAdmissions (spec 06 §9.1 step 2): live admissions from waiting_room_admission, one lot.
-- Admissions are written to PG before the JWT is returned, so this is the full set: nobody is
-- admitted twice. holdsUsed in PG lags ≤ 5 s; for the same jti the higher count wins.
-- KEYS: 1 leader, 2 active
-- ARGV: 1 leaderId, 2 key prefix, 3.. tuples of (cid, jti, seq, admExp, admJwt, holdsUsed)
-- Reply: {'NOT_LEADER'} | {'OK', restored}
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local n = 0
for i = 3, #ARGV, 6 do
  local key = ARGV[2] .. 'e:' .. ARGV[i]
  local cur = redis.call('HMGET', key, 'status', 'jti', 'holdsUsed', 'firstTryAt')
  if cur[1] ~= 'REVOKED' then
    local holds = tonumber(ARGV[i + 5])
    if cur[2] == ARGV[i + 1] then holds = math.max(holds, tonumber(cur[3]) or 0) end
    redis.call('HSET', key, 'seq', ARGV[i + 2], 'status', 'ADMITTED', 'jti', ARGV[i + 1], 'admExp', ARGV[i + 3],
      'admJwt', ARGV[i + 4], 'holdsUsed', int_str(holds), 'firstTryAt', cur[4] or '')
    touch(key)
    redis.call('ZADD', KEYS[2], ARGV[i + 3], ARGV[i + 1])
    n = n + 1
  end
end
return { 'OK', n }
