-- advance: one controller tick (spec 06 §6.1 steps 4 and 7).
-- KEYS: 1 leader, 2 issued, 3 serving, 4 activeClock, 5 passed
-- ARGV: 1 leaderId, 2 step, 3 dtMs, 4 counting ('1'|'0'), 5 key prefix, 6 skip (optional)
-- skip: numbers nobody holds (recovery gap, §6.3 last note). Moves N without counting stats.called.
-- Reply: {'NOT_LEADER'} | {'OK', serving, activeClock}
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return { 'NOT_LEADER' } end

local clock
if ARGV[4] == '1' then
  clock = tonumber(redis.call('INCRBY', KEYS[4], ARGV[3]))
else
  clock = tonumber(redis.call('GET', KEYS[4]) or '0')
end

local issued = tonumber(redis.call('GET', KEYS[2]) or '0')
local serving = tonumber(redis.call('GET', KEYS[3]) or '0')
local skip = math.max(0, math.min(tonumber(ARGV[6] or '0') or 0, issued - serving))
if skip > 0 then serving = tonumber(redis.call('INCRBY', KEYS[3], skip)) end
local actual = math.max(0, math.min(tonumber(ARGV[2]), issued - serving))
if actual > 0 then serving = tonumber(redis.call('INCRBY', KEYS[3], actual)) end

-- member = activeClock ms, zero-padded so that equal scores (N unchanged) sort by time
redis.call('ZADD', KEYS[5], serving, string.format('%016.0f', clock))
redis.call('ZREMRANGEBYRANK', KEYS[5], 0, -7201)   -- keep ~2 h at 1 tick/s
bump(ARGV[5], 'called', actual)
return { 'OK', int_str(serving), int_str(clock) }
