-- setTouchedCursor: the controller's Redis → PG ticket reconcile cursor, written only by the leader and only
-- while cfg still names the session the pass started for (a session reset in between unlinked the old
-- cursor; a stale pass must not plant it in the new session's keyspace).
-- KEYS: 1 leader, 2 cfg, 3 touchedCursor; ARGV: 1 leaderId, 2 sessionId, 3 cursor. Reply: 1 written, 0 not.
if not is_leader(KEYS[1], ARGV[1]) then return 0 end
if redis.call('HGET', KEYS[2], 'sessionId') ~= ARGV[2] then return 0 end
redis.call('SET', KEYS[3], ARGV[3])
return 1
