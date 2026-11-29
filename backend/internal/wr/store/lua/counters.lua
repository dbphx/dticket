-- counters: one consistent read for the controller tick (spec 06 §6.1 steps 7-8). Read-only.
-- KEYS: 1 issued, 2 serving, 3 ceiling, 4 activeClock, 5 active
-- Reply: {issued, serving, ceiling, activeClock, activeCount, carriedCount}; activeCount = ZCOUNT active
-- (now +inf: every live member, admissions and carried buyers (carry:{orderId}, sync_carried.lua) alike;
-- carriedCount = the live carry: members among them.
local now = now_ms()
local function n(k) return tonumber(redis.call('GET', k) or '0') end
local live = redis.call('ZRANGEBYSCORE', KEYS[5], '(' .. int_str(now), '+inf')
local carried = 0
for _, m in ipairs(live) do
  if string.sub(m, 1, 6) == 'carry:' then carried = carried + 1 end
end
return {
  int_str(n(KEYS[1])), int_str(n(KEYS[2])), int_str(n(KEYS[3])), int_str(n(KEYS[4])), #live, carried,
}
