-- compareDel: DEL KEYS[1] only if it still holds ARGV[1]. Reply 1 = deleted, 0 = value differs / missing.
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end
return 0
