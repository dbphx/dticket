package core

import "github.com/dticket/backend/internal/contracts/wrredis"

// Keys holds the Redis key names for one queue (spec 06 §5.3). The names are the shared Redis contract with
// commerce (plan services-split Task 14): they live in internal/contracts/wrredis, owned by the waiting room
// and golden-tested there; this alias keeps the queue's call sites.
type Keys = wrredis.Keys

func NewKeys(qid string) Keys { return wrredis.NewKeys(qid) }
