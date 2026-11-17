-- restoreCounters (spec 06 §9.1 step 2, §5.5). Never moves a counter back: Redis may be ahead of PG
-- after a failover that lost nothing.
-- KEYS: 1 leader, 2 serving, 3 activeClock, 4 issued, 5 gap
-- ARGV: 1 leaderId, 2 serving (PG), 3 activeClock (PG), 4 issued_ceiling (PG), 5 highest number PG knows was issued
-- Reply: {'NOT_LEADER'} | {'OK', oldIssued, issued}
-- issued := max(issued, issued_ceiling). Numbers after the highest one anybody can hold are recorded
-- as a gap range, ADDED to the gap ZSET (member 'from:to', score from): an earlier, interrupted run's
-- gap is never lost. advance.lua jumps every gap N reaches (§6.3).
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local function n(k) return tonumber(redis.call('GET', k) or '0') end
local function raise(k, v) if v > n(k) then redis.call('SET', k, int_str(v)) end end
raise(KEYS[2], tonumber(ARGV[2]))
raise(KEYS[3], tonumber(ARGV[3]))
local old = n(KEYS[4])
local issued = math.max(old, tonumber(ARGV[4]))
redis.call('SET', KEYS[4], int_str(issued))
local from = math.max(old, tonumber(ARGV[5])) + 1
if issued >= from then
  redis.call('ZADD', KEYS[5], from, int_str(from) .. ':' .. int_str(issued))
end
return { 'OK', int_str(old), int_str(issued) }
