package adapters

import (
	"context"
	"net/http"
	"regexp"
)

type StaffAuth interface {
	Verify(ctx context.Context, headers http.Header) (staffID string, err error)
}

var uuidRe = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type MockStaffAuth struct{}

func (MockStaffAuth) Verify(_ context.Context, headers http.Header) (string, error) {
	v := headers.Values("X-Dev-Staff")
	if len(v) != 1 || !uuidRe.MatchString(v[0]) {
		return "", newAuthError("X-Dev-Staff must be a UUID")
	}
	return v[0], nil
}

type RealStaffAuth struct{}

func (RealStaffAuth) Verify(context.Context, http.Header) (string, error) {
	// TODO(spec 04): staff JWT + step-up 2FA. Until then every staff request is unauthenticated (401), never a 500.
	return "", newAuthError("staff auth not implemented (spec 04)")
}
