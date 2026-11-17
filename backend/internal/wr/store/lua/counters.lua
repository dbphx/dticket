-- counters: one consistent read for the controller tick (spec 06 §6.1 steps 7-8). Read-only.
-- KEYS: 1 issued, 2 serving, 3 ceiling, 4 activeClock, 5 active
-- Reply: {issued, serving, ceiling, activeClock, activeCount}; activeCount = ZCOUNT active (now +inf
local now = now_ms()
local function n(k) return tonumber(redis.call('GET', k) or '0') end
return {
  int_str(n(KEYS[1])), int_str(n(KEYS[2])), int_str(n(KEYS[3])), int_str(n(KEYS[4])),
  redis.call('ZCOUNT', KEYS[5], '(' .. int_str(now), '+inf'),
}
