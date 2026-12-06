-- redeem (spec 06 §7.3 steps 1–12). Step order matters.
-- KEYS: 1 cfg, 2 e:{cid}, 3 rvc:{cid}, 4 serving, 5 activeClock, 6 passed, 7 active, 8 bucket1, 9 door
-- ARGV: 1 ticketSeq, 2 jti, 3 key prefix, 4 cid, 5 doorLiveMs, 6 lineLiveMs
-- line (GO-API-142, step 10a): {prefix}line, a ZSET {cid: seq} of WAITING buyers (common.lua line_add). A place
-- in the checkout goes to the lowest called number that is still alive: a higher number is refused
-- (WR_BUSY QUEUE_AHEAD) while the free places are no more than the alive called numbers below it. Alive = not
-- tried yet and called within lineLiveMs (activeClock), or refused at the door within lineLiveMs (wall ms).
-- door (GO-API-124 F2): a ZSET {cid: last refusal ms}. A refusal by valve 1 (step 11) or a full checkout
-- (step 10) adds / re-scores the buyer and answers the live door size (refused within doorLiveMs) for the
-- retry hint; the reservation (step 12) and an expired window (step 8) take the buyer out; members idle for
-- 6 × doorLiveMs are trimmed, and the key expires after that long without a refusal.
-- Reply (last element is always metaJson):
--   {'ADMITTED_EXISTING', admJwt, meta} | {'RESERVED', jti, exp, meta}
-- | {'PENDING', jti, reservedAtMs, seq, meta}   (reserved, JWT never committed: HTTP self-heals)
-- | {'ERROR', code, detailsJson or '', meta}
-- meta: {firstTryAt = '<clock>'} when step 9 set it now, {usedUp = 1} when step 2 flipped to USED_UP.
-- HTTP persists both to waiting_room_ticket whatever the outcome (§7.3, §9.1).

local meta = {}
local function out(t)
  t[#t + 1] = cjson.encode(meta)
  return t
end

local function err(code, details)
  return out({ 'ERROR', code, details and cjson.encode(details) or '' })
end

if redis.call('EXISTS', KEYS[1]) == 0 then return err('WR_RECOVERING') end
local c = redis.call('HMGET', KEYS[1], 'state', 'hardPause', 'brakeFactor', 'rate', 'burst', 'maxActive',
  'admissionTtlS', 'redeemWindowS')
local state = c[1]
if not state or state == 'RECOVERING' then return err('WR_RECOVERING') end
if state == 'OFF' then return err('WR_OFF') end

local now = now_ms()
local ekey = KEYS[2]
local e = read_entry(ekey)

-- 1. revoked
if redis.call('EXISTS', KEYS[3]) == 1 or (e and e.status == 'REVOKED') then return err('WR_REVOKED') end
-- no record (never joined, or TTL gone): client re-joins (join branch 4 restores from PG)
if not e then return err('WR_TICKET_EXPIRED', { reason = 'NO_ENTRY' }) end

-- 2. already admitted and still valid: idempotent
if e.status == 'ADMITTED' then
  local exp = tonumber(e.admExp)
  if exp and exp > now then
    -- reserved but JWT not committed (in flight, or stranded by a crash): HTTP settles it from PG
    if e.admJwt == '' then
      local r = redis.call('HMGET', ekey, 'resAt', 'updatedAt')
      return out({ 'PENDING', e.jti, r[1] or r[2] or '0', e.seq })
    end
    return out({ 'ADMITTED_EXISTING', e.admJwt })
  end
  -- admission ran out → USED_UP
  redis.call('HSET', ekey, 'status', 'USED_UP')
  touch(ekey)
  e.status = 'USED_UP'
  meta.usedUp = 1
end

-- 3. finished numbers
if e.status == 'USED_UP' or e.status == 'ABANDONED' or e.status == 'EXPIRED' then
  return err('WR_TICKET_EXPIRED')
end

-- 4. pre-queue, not opened yet
if e.seq == '' then return err('WR_NOT_YET') end
local seq = tonumber(e.seq)

-- 5. stale ticket; HTTP signs the right ticket from details.seq
if tonumber(ARGV[1]) ~= seq then return err('WR_TICKET_STALE', { seq = seq }) end

-- 6. not called yet (nobody is called before ACTIVE)
local serving = tonumber(redis.call('GET', KEYS[4]) or '0')
if state == 'PREQUEUE' or state == 'OPENING' or seq > serving then
  return err('WR_NOT_YET', { serving = serving })
end

-- 7. paused
local brake = tonumber(c[3]) or 0
if c[2] == '1' or brake == 0 then return err('WR_PAUSED') end

-- 8. redeem window, measured in activeClock (hardPause/RECOVERING do not count)
local clock = tonumber(redis.call('GET', KEYS[5]) or '0')
local hit = redis.call('ZRANGEBYSCORE', KEYS[6], seq, '+inf', 'LIMIT', 0, 1, 'WITHSCORES')
-- no passed record (trimmed/lost): be lenient, start the window now
local calledClock = tonumber(hit[1]) or clock
local ref = tonumber(e.firstTryAt) or clock
if ref - calledClock > tonumber(c[8]) * 1000 then
  redis.call('HSET', ekey, 'status', 'EXPIRED')
  touch(ekey)
  line_del(ekey)
  if KEYS[9] then redis.call('ZREM', KEYS[9], ARGV[4]) end
  return err('WR_TICKET_EXPIRED')
end

-- 9. first try of this number: once inside the window, 429 retries never expire it
if e.firstTryAt == '' then
  redis.call('HSET', ekey, 'firstTryAt', int_str(clock))
  touch(ekey)
  meta.firstTryAt = int_str(clock)
  -- a called buyer came (admitted or not): the stepper's show-up ratio (GO-API-124 F2)
  bump(ARGV[3], 'arrivals', 1)
end

-- at_door: the buyer waits for valve 1 or for a place in the checkout; returns the live door size.
-- It also keeps the buyer in line (an entry written before GO-API-142, or by a path that missed it).
local function at_door()
  line_add(ekey, e.seq)
  local live = tonumber(ARGV[5] or '10000')
  redis.call('ZADD', KEYS[9], now, ARGV[4])
  redis.call('ZREMRANGEBYSCORE', KEYS[9], '-inf', '(' .. int_str(now - 6 * live))
  redis.call('PEXPIRE', KEYS[9], 6 * live)
  return redis.call('ZCOUNT', KEYS[9], int_str(now - live), '+inf')
end

-- 10. checkout full (expired admissions do not count); the buyer waits at the door too (review round 1)
if redis.call('ZCOUNT', KEYS[7], '(' .. int_str(now), '+inf') >= tonumber(c[6]) then
  bump(ARGV[3], 'redeem429', 1)
  if not KEYS[9] then return err('WR_BUSY', { reason = 'CHECKOUT_FULL', maxActive = tonumber(c[6]) }) end
  return err('WR_BUSY', { reason = 'CHECKOUT_FULL', maxActive = tonumber(c[6]), door = at_door() })
end

-- 10a. FIFO among the called (GO-API-142): the free places go to the lowest alive called numbers first.
-- Cheap when places are to spare: ZCOUNT of the line below seq (alive or not) < free → no scan. Otherwise scan
-- the lowest members (at most LINE_SCAN), prune the dead ones, and refuse while what is left below ≥ free
-- (members past the scan count as alive: conservative, the next try scans on from a shorter line).
local LINE_SCAN = 200
local free = tonumber(c[6]) - redis.call('ZCOUNT', KEYS[7], '(' .. int_str(now), '+inf')
local lineKey = ARGV[3] .. 'line'
local below = '(' .. int_str(seq)
if redis.call('ZCOUNT', lineKey, '-inf', below) >= free then
  local lineLive = tonumber(ARGV[6] or '15000')
  local ahead = 0
  local m = redis.call('ZRANGEBYSCORE', lineKey, '-inf', below, 'WITHSCORES', 'LIMIT', 0, LINE_SCAN)
  for i = 1, #m, 2 do
    local ocid, oseq = m[i], tonumber(m[i + 1])
    local o = redis.call('HMGET', ARGV[3] .. 'e:' .. ocid, 'status', 'seq', 'firstTryAt')
    local alive = false
    if o[1] == 'WAITING' and tonumber(o[2]) == oseq and oseq <= serving then
      if o[3] and o[3] ~= '' then
        local seen = KEYS[9] and tonumber(redis.call('ZSCORE', KEYS[9], ocid))
        alive = seen ~= nil and seen >= now - lineLive
      else
        local h = redis.call('ZRANGEBYSCORE', KEYS[6], oseq, '+inf', 'LIMIT', 0, 1)
        local calledAt = tonumber(h[1]) or clock
        alive = clock - calledAt <= lineLive
      end
    end
    if alive then
      ahead = ahead + 1
      if ahead >= free then break end
    else
      redis.call('ZREM', lineKey, ocid)
    end
  end
  if redis.call('ZCOUNT', lineKey, '-inf', below) >= free then
    bump(ARGV[3], 'redeem429', 1)
    if not KEYS[9] then return err('WR_BUSY', { reason = 'QUEUE_AHEAD', maxActive = tonumber(c[6]) }) end
    return err('WR_BUSY', { reason = 'QUEUE_AHEAD', maxActive = tonumber(c[6]), door = at_door() })
  end
end

-- 11. valve 1: token bucket, refill rate × brakeFactor per second, capacity burst
local rate = (tonumber(c[4]) or 0) * brake
local burst = tonumber(c[5]) or 0
local b = redis.call('HMGET', KEYS[8], 'tokens', 'ts')
local tokens, ts = tonumber(b[1]), tonumber(b[2])
if not tokens or not ts then tokens, ts = burst, now end
tokens = math.min(burst, tokens + math.max(0, now - ts) * rate / 1000)
if tokens < 1 then
  redis.call('HSET', KEYS[8], 'tokens', tostring(tokens), 'ts', int_str(now))
  bump(ARGV[3], 'redeem429', 1)
  if not KEYS[9] then return err('WR_BUSY', { reason = 'RATE' }) end
  return err('WR_BUSY', { reason = 'RATE', door = at_door() })
end
redis.call('HSET', KEYS[8], 'tokens', tostring(tokens - 1), 'ts', int_str(now))
if KEYS[9] then redis.call('ZREM', KEYS[9], ARGV[4]) end

-- 12. reserve: ADMITTED without JWT until commitAdmission
local exp = int_str(now + tonumber(c[7]) * 1000)
redis.call('ZADD', KEYS[7], exp, ARGV[2])
redis.call('HSET', ekey, 'status', 'ADMITTED', 'jti', ARGV[2], 'admExp', exp, 'admJwt', '', 'holdsUsed', '0',
  'resAt', int_str(now))
touch(ekey)
line_del(ekey)
bump(ARGV[3], 'redeems', 1)
return out({ 'RESERVED', ARGV[2], exp })
