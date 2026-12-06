-- Shared helpers, prepended to every script by scripts.go (Redis Lua has no require).
-- Time always comes from redis TIME, never from the calling task (spec 06 §5.3).
local ENTRY_TTL = 86400   -- e:{cid}: 24 h, refreshed on every write
local STATS_TTL = 3600    -- stats:{sec}: 1 h
-- updatedAt last: Redis TIME ms of the entry's last write (touch); Go stamps the PG ticket row with it.
local ENTRY_FIELDS = { 'seq', 'status', 'firstTryAt', 'jti', 'admExp', 'admJwt', 'holdsUsed', 'updatedAt' }

local function now_ms()
  local t = redis.call('TIME')
  return tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
end

local function int_str(n)
  return string.format('%.0f', n)
end

-- HINCRBY stats:{sec} field n. The key is derived from TIME, so it cannot be passed in KEYS;
-- fine on a standalone/primary Redis (single slot is not required).
local function bump(prefix, field, n)
  local key = prefix .. 'stats:' .. redis.call('TIME')[1]
  redis.call('HINCRBY', key, field, n)
  redis.call('EXPIRE', key, STATS_TTL)
end

-- Returns a table keyed by ENTRY_FIELDS ('' for missing), or nil when the hash does not exist.
local function read_entry(key)
  if redis.call('EXISTS', key) == 0 then return nil end
  local v = redis.call('HMGET', key, unpack(ENTRY_FIELDS))
  local e = {}
  for i, f in ipairs(ENTRY_FIELDS) do e[f] = v[i] or '' end
  return e
end

local function entry_reply(kind, e)
  local out = { kind }
  for _, f in ipairs(ENTRY_FIELDS) do out[#out + 1] = e[f] end
  return out
end

-- Every entry write ends with touch: refresh the TTL and stamp updatedAt (Redis TIME ms), which
-- recovery compares with waiting_room_ticket.updated_at to keep whichever copy is newer (§9.1).
-- It also records the cid in the change feed {prefix}touched (ZSET, score = updatedAt) that the
-- controller's Redis→PG reconcile reads (chaos CH-14). The feed key is derived from the entry key
-- ({prefix}e:{cid}), like bump's stats key: fine on a standalone/primary Redis. Returns the stamp.
local function touch(key)
  local at = int_str(now_ms())
  redis.call('HSET', key, 'updatedAt', at)
  redis.call('EXPIRE', key, ENTRY_TTL)
  local prefix, cid = string.match(key, '^(.*)e:([^:]+)$')
  if prefix then redis.call('ZADD', prefix .. 'touched', at, cid) end
  return at
end

local function is_leader(key, id)
  return redis.call('GET', key) == id
end

-- line (GO-API-142): {prefix}line, a ZSET {cid: seq} of WAITING buyers with a number, so redeem can see the
-- called buyers below a seq (§7.3 step 10a). Derived from the entry key like touch. An index only: a member
-- whose entry is no longer WAITING with that seq is stale and redeem prunes it.
local function line_add(ekey, seq)
  local prefix, cid = string.match(ekey, '^(.*)e:([^:]+)$')
  if prefix and seq and seq ~= '' then
    redis.call('ZADD', prefix .. 'line', seq, cid)
    redis.call('EXPIRE', prefix .. 'line', ENTRY_TTL)
  end
end

local function line_del(ekey)
  local prefix, cid = string.match(ekey, '^(.*)e:([^:]+)$')
  if prefix then redis.call('ZREM', prefix .. 'line', cid) end
end

-- line_alive: does line member (cid, seq) still hold its place for the checkout (§7.3 step 10a)? Only a called
-- (seq <= serving) WAITING entry with that seq. Seen at the door within lineLiveMs (any refusal, WR_PAUSED
-- included, so a hard pause keeps the waiters alive) → alive. Otherwise only a buyer who never tried: called
-- within lineLiveMs of activeClock (no passed record → dead). Shared by redeem.lua and prune_line.lua.
local function line_alive(prefix, cid, seq, serving, clock, now, lineLive, doorKey, passedKey)
  if seq > serving then return false end
  local o = redis.call('HMGET', prefix .. 'e:' .. cid, 'status', 'seq', 'firstTryAt')
  if o[1] ~= 'WAITING' or tonumber(o[2]) ~= seq then return false end
  local seen = doorKey and tonumber(redis.call('ZSCORE', doorKey, cid))
  if seen and seen >= now - lineLive then return true end
  if o[3] and o[3] ~= '' then return false end
  local h = redis.call('ZRANGEBYSCORE', passedKey, seq, '+inf', 'LIMIT', 0, 1)
  local calledAt = tonumber(h[1]) or (clock - lineLive - 1)
  return clock - calledAt <= lineLive
end
