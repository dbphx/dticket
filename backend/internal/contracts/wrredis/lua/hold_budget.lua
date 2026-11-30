-- holdBudget (spec 06 §7.9 steps 5–6): valve 2 for one POST /v1/me/orders, atomically.
--   1. per admission, on e:{sub} (read only here): the entry must hold the token's jti (an entry with an EMPTY
--      jti, which restore_entries writes before restore_admissions brings the jti back (§9.1), is answered like
--      a missing entry: NO_ENTRY); holdsUsed < holdBudget;
--      and at least `spacing` ms since the last hold OF THIS jti (lastHoldJti). Task 4's redeem resets
--      holdsUsed for a new jti but leaves lastHoldAt, so lastHoldAt only counts while lastHoldJti == jti.
--   2. global: token bucket bucket2, refill holdRate/s, capacity holdRate.
--   3. only when both pass: take the bucket token AND holdsUsed++ / lastHoldAt / lastHoldJti, refresh TTL.
-- So a global 503 never burns the customer's budget, and a 429 never takes a global token.
-- KEYS: 1 e:{sub}, 2 bucket2
-- ARGV: 1 jti, 2 key prefix (for stats:{sec}), 3 skipEntry ('1' = the caller checks the per-admission
--       budget itself, e.g. e:{sub} is missing; only the bucket runs), 4 spacing ms, 5 holdBudget, 6 holdRate
--       (5–6 from the guard's resolved state: cfg, or the PG session while cfg is missing)
-- Reply: {'OK', holdsUsed} | {'BUDGET', retryAfterMs (-1 = budget used up)} | {'JTI_MISMATCH'} | {'NO_ENTRY'} | {'BUSY'}
-- Stats (HINCRBY stats:{sec}): holds on OK, hold429 on BUDGET, hold503 on BUSY.
local ENTRY_TTL = 86400
local STATS_TTL = 3600
local BUCKET_TTL_MS = 60000

local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local function int_str(n) return string.format('%.0f', n) end
local function bump(field)
  local key = ARGV[2] .. 'stats:' .. t[1]
  redis.call('HINCRBY', key, field, 1)
  redis.call('EXPIRE', key, STATS_TTL)
end

local budget = tonumber(ARGV[5]) or 6
local rate = tonumber(ARGV[6]) or 150
local jti = ARGV[1]
local skip = ARGV[3] == '1'
local spacing = tonumber(ARGV[4]) or 3000

-- 1. per admission (no writes yet)
local used = 0
if not skip then
  if redis.call('EXISTS', KEYS[1]) == 0 then return { 'NO_ENTRY' } end
  local e = redis.call('HMGET', KEYS[1], 'jti', 'holdsUsed', 'lastHoldAt', 'lastHoldJti')
  if not e[1] or e[1] == '' then return { 'NO_ENTRY' } end
  if e[1] ~= jti then return { 'JTI_MISMATCH' } end
  used = tonumber(e[2]) or 0
  if used >= budget then
    bump('hold429')
    return { 'BUDGET', -1 }
  end
  local last = tonumber(e[3])
  if last and e[4] == jti and now - last < spacing then
    bump('hold429')
    return { 'BUDGET', int_str(spacing - (now - last)) }
  end
end

-- 2. global bucket
local b = redis.call('HMGET', KEYS[2], 'tokens', 'ts')
local tokens, ts = tonumber(b[1]), tonumber(b[2])
if not tokens or not ts then tokens, ts = rate, now end
tokens = math.min(rate, tokens + math.max(0, now - ts) * rate / 1000)
if tokens < 1 then
  redis.call('HSET', KEYS[2], 'tokens', tostring(tokens), 'ts', int_str(now))
  redis.call('PEXPIRE', KEYS[2], BUCKET_TTL_MS)
  bump('hold503')
  return { 'BUSY' }
end
redis.call('HSET', KEYS[2], 'tokens', tostring(tokens - 1), 'ts', int_str(now))
redis.call('PEXPIRE', KEYS[2], BUCKET_TTL_MS)

-- 3. commit the hold
if not skip then
  used = used + 1
  redis.call('HSET', KEYS[1], 'holdsUsed', int_str(used), 'lastHoldAt', int_str(now), 'lastHoldJti', jti)
  redis.call('EXPIRE', KEYS[1], ENTRY_TTL)
end
bump('holds')
return { 'OK', int_str(used) }
