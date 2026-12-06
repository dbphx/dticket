-- assignOpen (spec 06 §6.2 step 4): one lot of the pre-queue shuffle, after PG holds it.
-- Sets seq + WAITING only on entries still PRE (a user who left meanwhile keeps ABANDONED).
-- KEYS: 1 leader; ARGV: 1 leaderId, 2 key prefix, 3.. cid, seq pairs.
-- Reply: {'NOT_LEADER'} | {'OK', assigned, skipped cid...} (skipped: no longer PRE, PG must be reverted)
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local n = 0
local skipped = {}
for i = 3, #ARGV, 2 do
  local key = ARGV[2] .. 'e:' .. ARGV[i]
  if redis.call('HGET', key, 'status') == 'PRE' then
    redis.call('HSET', key, 'seq', ARGV[i + 1], 'status', 'WAITING')
    line_add(key, ARGV[i + 1])
    touch(key)
    n = n + 1
  else
    skipped[#skipped + 1] = ARGV[i]
  end
end
local out = { 'OK', n }
for _, c in ipairs(skipped) do out[#out + 1] = c end
return out
