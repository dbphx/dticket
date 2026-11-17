-- advance: one controller tick (spec 06 §6.1 steps 4 and 7).
-- KEYS: 1 leader, 2 issued, 3 serving, 4 activeClock, 5 passed, 6 gap (ZSET 'from:to', score from)
-- ARGV: 1 leaderId, 2 step, 3 dtMs, 4 counting ('1'|'0'), 5 key prefix, 6 skipGaps ('1'|'0')
-- skipGaps: if N+1 is inside a recovery gap (numbers nobody holds, §6.3 last note), N jumps to its end,
-- repeatedly for adjacent gaps, without counting stats.called; that tick calls nobody else. Gaps are
-- removed here, in the same script as the jump, so a failed advance never loses one.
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
local jumped = false
if ARGV[6] == '1' then
  for _ = 1, 64 do
    local g = redis.call('ZRANGEBYSCORE', KEYS[6], '-inf', int_str(serving + 1), 'LIMIT', 0, 1)
    if #g == 0 then break end
    local to = tonumber(string.match(g[1], ':(%d+)$'))
    redis.call('ZREM', KEYS[6], g[1])
    local target = math.min(to, issued)
    if target > serving then
      redis.call('SET', KEYS[3], int_str(target))
      serving = target
      jumped = true
    end
  end
end
local actual = 0
if not jumped then actual = math.max(0, math.min(tonumber(ARGV[2]), issued - serving)) end
if actual > 0 then serving = tonumber(redis.call('INCRBY', KEYS[3], actual)) end

-- member = activeClock ms, zero-padded so that equal scores (N unchanged) sort by time
redis.call('ZADD', KEYS[5], serving, string.format('%016.0f', clock))
redis.call('ZREMRANGEBYRANK', KEYS[5], 0, -7201)   -- keep ~2 h at 1 tick/s
bump(ARGV[5], 'called', actual)
return { 'OK', int_str(serving), int_str(clock) }
