package store

import (
	"sync"

	"github.com/redis/go-redis/v9"
)

// Registry hands out the Store of each queue id; one Store per qid, cached. Safe for concurrent use.
// The caller passes a validated qid ("main" or a lower-case event uuid; a session's queue_id from PG is).
type Registry struct {
	rdb *redis.Client
	m   sync.Map // qid -> *Store
}

func NewRegistry(rdb *redis.Client) *Registry { return &Registry{rdb: rdb} }

// For is the Store bound to qid.
func (r *Registry) For(qid string) *Store {
	if v, ok := r.m.Load(qid); ok {
		return v.(*Store)
	}
	v, _ := r.m.LoadOrStore(qid, New(r.rdb, qid))
	return v.(*Store)
}
