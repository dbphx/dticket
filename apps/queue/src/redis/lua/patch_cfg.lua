-- patchCfg: leader-gated HSET of only the given cfg fields. Never state/gen/epoch: those belong to
-- transitions (CAS), the opening job and recovery, and a stale snapshot must not revert them (§9.2).
-- KEYS: 1 leader, 2 cfg; ARGV: 1 leaderId, 2.. field/value pairs.
-- Reply 1 = written, 0 = not leader or cfg missing (never creates a partial cfg).
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
if redis.call('EXISTS', KEYS[2]) == 0 then return 0 end
for i = 2, #ARGV, 2 do
  local f = ARGV[i]
  if f == 'state' or f == 'gen' or f == 'epoch' then return redis.error_reply('patchCfg: field ' .. f .. ' is not patchable') end
end
if #ARGV > 1 then redis.call('HSET', KEYS[2], unpack(ARGV, 2)) end
return 1
