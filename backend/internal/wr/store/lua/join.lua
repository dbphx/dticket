-- join (spec 06 §7.2 step 5). Branch order matters.
-- KEYS: 1 cfg, 2 e:{cid}, 3 rvc:{cid}, 4 issued, 5 ceiling, 6 pre
-- ARGV: 1 cid, 2 ticketSeq ('' = none), 3 key prefix
-- Reply: {'STATE', state} | {'REVOKED'} | {'NEED_PG_RESTORE'} | {'CEILING_REACHED'}
--      | {'ADMITTED'|'EXISTING'|'NEW', <entry fields in ENTRY_FIELDS order>}

-- cfg missing = Redis lost data → fail closed.
if redis.call('EXISTS', KEYS[1]) == 0 then return { 'STATE', 'RECOVERING' } end
local state = redis.call('HGET', KEYS[1], 'state')
-- §7.2 step 2 (state gate) runs before the branch table.
if state == 'OFF' or state == 'DRAINING' or state == 'RECOVERING' then return { 'STATE', state } end
if state ~= 'PREQUEUE' and state ~= 'OPENING' and state ~= 'ACTIVE' and state ~= 'PAUSED' then
  return { 'STATE', 'RECOVERING' }
end

local now = now_ms()
local e = read_entry(KEYS[2])

-- 1. revoked: final for the session
if redis.call('EXISTS', KEYS[3]) == 1 or (e and e.status == 'REVOKED') then return { 'REVOKED' } end

if e then
  if e.status == 'ADMITTED' then
    -- 2. live admission: hand it back
    local exp = tonumber(e.admExp)
    if exp and exp > now then return entry_reply('ADMITTED', e) end
    -- lapsed admission is USED_UP → falls through to branch 5
  elseif e.status == 'PRE' or e.status == 'WAITING' then
    -- 3. same record (reload, other device)
    return entry_reply('EXISTING', e)
  end
elseif ARGV[2] ~= '' then
  -- 4. no record but a ticket: Redis lost data, the caller restores from PG
  return { 'NEED_PG_RESTORE' }
end

-- 5. new number (ABANDONED / EXPIRED / USED_UP / missing). Never hands back an old seq.
local seq = ''
local status
if state == 'PREQUEUE' then
  redis.call('SADD', KEYS[6], ARGV[1])
  status = 'PRE'
else
  local issued = tonumber(redis.call('GET', KEYS[4]) or '0')
  local ceiling = tonumber(redis.call('GET', KEYS[5]) or '0')
  if issued >= ceiling then return { 'CEILING_REACHED' } end
  seq = int_str(redis.call('INCR', KEYS[4]))
  status = 'WAITING'
end

local fresh = { seq = seq, status = status, firstTryAt = '', jti = '', admExp = '', admJwt = '', holdsUsed = '0' }
redis.call('DEL', KEYS[2])
redis.call('HSET', KEYS[2], 'seq', fresh.seq, 'status', fresh.status, 'firstTryAt', '', 'jti', '',
  'admExp', '', 'admJwt', '', 'holdsUsed', '0')
fresh.updatedAt = touch(KEYS[2])
if status == 'WAITING' then line_add(KEYS[2], seq) end
bump(ARGV[3], 'joins', 1)
return entry_reply('NEW', fresh)
