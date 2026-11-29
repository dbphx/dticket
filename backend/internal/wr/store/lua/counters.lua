-- counters: one consistent read for the controller tick (spec 06 §6.1 steps 7-8). Read-only.
-- KEYS: 1 issued, 2 serving, 3 ceiling, 4 activeClock, 5 active, 6 carried
-- Reply: {issued, serving, ceiling, activeClock, activeCount, carriedCount}; activeCount = ZCOUNT active
-- (now +inf: every live member, admissions and carried buyers (carry:{orderId}, sync_carried.lua) alike;
-- carriedCount = ZCOUNT carried (now +inf), the companion zset of the carry: members. No full scan.
local now = '(' .. int_str(now_ms())
local function n(k) return tonumber(redis.call('GET', k) or '0') end
return {
  int_str(n(KEYS[1])), int_str(n(KEYS[2])), int_str(n(KEYS[3])), int_str(n(KEYS[4])),
  redis.call('ZCOUNT', KEYS[5], now, '+inf'), redis.call('ZCOUNT', KEYS[6], now, '+inf'),
}
