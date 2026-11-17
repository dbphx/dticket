//go:build int

package controller_test

// Registers controller.AdminActionForTest with the real admin service, for the M1 opening test
// (opening_int_test.go). An external test package may import internal/wr/admin, which imports controller.

import (
	"context"

	"github.com/google/uuid"

	"github.com/dticket/backend/internal/wr/admin"
	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

var adminStaff = uuid.NewString()

func init() {
	controller.AdminActionForTest = func(ctx context.Context, repo *pg.Repo, st *store.Store, sid, action string) (string, error) {
		res, err := admin.New(admin.Deps{Repo: repo, Store: st}).Action(ctx, sid, action, adminStaff, map[string]any{})
		if err != nil {
			return "", err
		}
		return res.State, nil
	}
}
