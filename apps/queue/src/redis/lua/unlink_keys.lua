-- unlinkKeys: leader-gated UNLINK of the keys in ARGV (opening cleanup, new-session reset).
-- KEYS: 1 leader; ARGV: 1 leaderId, 2.. keys. Reply: {'NOT_LEADER'} | {'OK', removed}
if not is_leader(KEYS[1], ARGV[1]) then return { 'NOT_LEADER' } end
local n = 0
for i = 2, #ARGV do n = n + redis.call('UNLINK', ARGV[i]) end
return { 'OK', n }
