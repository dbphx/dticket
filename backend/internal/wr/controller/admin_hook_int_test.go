//go:build int

package controller

import (
	"context"

	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// AdminActionForTest runs admin.Service.Action(sid, action) and returns the resulting PG state. It is
// set by the external test package (admin_action_ext_int_test.go), which may import internal/wr/admin;
// this package's own tests cannot (admin imports controller: an import cycle).
var AdminActionForTest func(ctx context.Context, repo *pg.Repo, st *store.Store, sid, action string) (string, error)
