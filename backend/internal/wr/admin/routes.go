package admin

import (
	"context"
	"mime"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/pg"
)

// BasePath is where the routes live (admin.routes.ts @Controller).
const BasePath = "/admin/v1/waiting-room/sessions"

// CustomersPath is the customer-level admin routes (block).
const CustomersPath = "/admin/v1/waiting-room/customers"

// EventsPath is the per-event gate switch (gate.go): GET, POST …/on, POST …/off.
const EventsPath = "/admin/v1/waiting-room/events"

// HTTP is what the routes borrow from the http layer that mounts them (body parsing, rendering).
type HTTP struct {
	// ParseBody is the http role's content-type parser (Fastify's); it returns the parsed JSON value.
	ParseBody func(*http.Request) (any, error)
	WriteJSON func(w http.ResponseWriter, status int, v any)
	// WriteError renders an error (including *Error) through the http role's error filter.
	WriteError func(w http.ResponseWriter, err error)
	StaffAuth  adapters.StaffAuth
}

// Register adds the admin routes (spec 06 §7.7, admin.routes.ts) to r: a thin adapter over Service.
// Auth: StaffAuth (mock: `X-Dev-Staff: <uuid>`); missing/invalid → 401.
// TODO(spec 04): RBAC `waiting_room.control` + 2FA step-up for every write route.
//
// Writes run on a ctx detached from the client (Node never cancels a request): a disconnect must not
// abort a revoke between its PG and Redis halves. The PG deadline still bounds them.
func Register(r chi.Router, svc *Service, h HTTP) {
	rt := &routes{svc: svc, h: h}
	r.Get(BasePath, rt.read(func(ctx context.Context, r *http.Request, _ string) (any, error) {
		sessions, err := svc.ListSessions(ctx, r.URL.Query().Get("eventId"), r.URL.Query().Get("queueId"))
		if err != nil {
			return nil, err
		}
		return map[string]any{"sessions": sessions}, nil
	}))
	r.Post(BasePath, rt.write(http.StatusCreated, func(ctx context.Context, r *http.Request, staff string, raw any) (any, error) {
		body, err := schemaInput(raw)
		if err != nil {
			return nil, err
		}
		return svc.CreateSession(ctx, body, staff)
	}))
	r.Get(BasePath+"/{id}", rt.read(func(ctx context.Context, r *http.Request, _ string) (any, error) {
		return svc.GetSession(ctx, chi.URLParam(r, "id"))
	}))
	r.Patch(BasePath+"/{id}", rt.write(http.StatusOK, func(ctx context.Context, r *http.Request, staff string, raw any) (any, error) {
		body, err := schemaInput(raw)
		if err != nil {
			return nil, err
		}
		return svc.PatchSession(ctx, chi.URLParam(r, "id"), body, staff)
	}))
	r.Post(BasePath+"/{id}/actions/{action}", rt.write(http.StatusOK, func(ctx context.Context, r *http.Request, staff string, raw any) (any, error) {
		body, err := schemaInput(raw)
		if err != nil {
			return nil, err
		}
		return svc.Action(ctx, chi.URLParam(r, "id"), chi.URLParam(r, "action"), staff, body)
	}))
	// Poll-friendly JSON (§7.7 allows poll 2 s instead of SSE).
	r.Get(BasePath+"/{id}/live", rt.read(func(ctx context.Context, r *http.Request, _ string) (any, error) {
		return svc.Live(ctx, chi.URLParam(r, "id"))
	}))
	r.Post(BasePath+"/{id}/revoke", rt.write(http.StatusOK, func(ctx context.Context, r *http.Request, staff string, raw any) (any, error) {
		body, _ := raw.(map[string]any) // b.customerIds / b.reason of obj(body)
		in := map[string]any{}
		if v, ok := body["customerIds"]; ok {
			in["customerIds"] = v
		}
		if v, ok := body["reason"]; ok {
			in["reason"] = v
		}
		return svc.Revoke(ctx, chi.URLParam(r, "id"), in, staff)
	}))
	r.Post(CustomersPath+"/{cid}/block", rt.write(http.StatusOK, func(ctx context.Context, r *http.Request, staff string, raw any) (any, error) {
		body, err := schemaInput(raw)
		if err != nil {
			return nil, err
		}
		return svc.BlockCustomer(ctx, chi.URLParam(r, "cid"), body, staff)
	}))
	r.Post(CustomersPath+"/{cid}/unblock", rt.write(http.StatusOK, func(ctx context.Context, r *http.Request, staff string, raw any) (any, error) {
		body, err := schemaInput(raw)
		if err != nil {
			return nil, err
		}
		return svc.UnblockCustomer(ctx, chi.URLParam(r, "cid"), body, staff)
	}))
	r.Get(BasePath+"/{id}/flags", rt.read(func(ctx context.Context, r *http.Request, _ string) (any, error) {
		q := r.URL.Query()
		filter := pg.FlagFilter{Rule: queryStr(q["rule"]), Status: queryStr(q["status"])}
		if err := checkFlagFilter(filter); err != nil {
			return nil, err
		}
		flags, err := svc.Flags(ctx, chi.URLParam(r, "id"), filter)
		if err != nil {
			return nil, err
		}
		return map[string]any{"flags": flags}, nil
	}))
	r.Post(BasePath+"/{id}/flags/{flagId}/dismiss", rt.write(http.StatusNoContent, func(ctx context.Context, r *http.Request, staff string, _ any) (any, error) {
		return nil, svc.DismissFlag(ctx, chi.URLParam(r, "id"), chi.URLParam(r, "flagId"), staff)
	}))
	r.Get(EventsPath+"/{id}", rt.read(func(ctx context.Context, r *http.Request, _ string) (any, error) {
		return svc.Gate(ctx, chi.URLParam(r, "id"))
	}))
	r.Post(EventsPath+"/{id}/on", rt.write(http.StatusOK, func(ctx context.Context, r *http.Request, staff string, raw any) (any, error) {
		body, err := schemaInput(raw)
		if err != nil {
			return nil, err
		}
		return svc.GateOn(ctx, chi.URLParam(r, "id"), body, staff)
	}))
	r.Post(EventsPath+"/{id}/off", rt.write(http.StatusOK, func(ctx context.Context, r *http.Request, staff string, _ any) (any, error) {
		return svc.GateOff(ctx, chi.URLParam(r, "id"), staff)
	}))
	r.Get(BasePath+"/{id}/report", rt.read(func(ctx context.Context, r *http.Request, _ string) (any, error) {
		return svc.Report(ctx, chi.URLParam(r, "id"))
	}))
}

// queryStr is `str(q.x)`: a single non-empty value, else undefined (a repeated key parses as an array).
func queryStr(v []string) *string {
	if len(v) != 1 || v[0] == "" {
		return nil
	}
	return &v[0]
}

type routes struct {
	svc *Service
	h   HTTP
}

func (rt *routes) staff(r *http.Request) (string, error) {
	return rt.h.StaffAuth.Verify(r.Context(), r.Header)
}

func (rt *routes) read(fn func(ctx context.Context, r *http.Request, staff string) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		staff, err := rt.staff(r)
		if err != nil {
			rt.h.WriteError(w, err)
			return
		}
		v, err := fn(r.Context(), r, staff)
		if err != nil {
			rt.h.WriteError(w, err)
			return
		}
		rt.h.WriteJSON(w, http.StatusOK, v)
	}
}

// write parses the body first (Fastify runs its content-type parser before the handler), then staff auth.
func (rt *routes) write(status int, fn func(ctx context.Context, r *http.Request, staff string, body any) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := jsonOnly(r); err != nil {
			rt.h.WriteError(w, err)
			return
		}
		raw, err := rt.h.ParseBody(r)
		if err != nil {
			rt.h.WriteError(w, err)
			return
		}
		staff, err := rt.staff(r)
		if err != nil {
			rt.h.WriteError(w, err)
			return
		}
		v, err := fn(context.WithoutCancel(r.Context()), r, staff, raw)
		if err != nil {
			rt.h.WriteError(w, err)
			return
		}
		if status == http.StatusNoContent {
			w.WriteHeader(status)
			return
		}
		rt.h.WriteJSON(w, status, v)
	}
}

// jsonOnly (round 4 M4): an admin write with a body must be application/json. A cross-site form can only
// send text/plain or a form encoding without a CORS preflight, so this keeps the admin writes safe should
// staff auth ever ride on a cookie. A bodyless request (no Content-Length, no Content-Type) is fine.
func jsonOnly(r *http.Request) error {
	ct := r.Header.Get("Content-Type")
	if ct == "" && r.ContentLength == 0 {
		return nil
	}
	if mt, _, err := mime.ParseMediaType(ct); err == nil && mt == "application/json" {
		return nil
	}
	return &Error{Code: "UNSUPPORTED_MEDIA_TYPE", Status: http.StatusUnsupportedMediaType}
}

// schemaInput is `obj(body)` fed to a zod object schema: a non-object body is {} (obj), except an array,
// which obj passes through (typeof [] is 'object') and the schema then rejects.
func schemaInput(raw any) (map[string]any, error) {
	switch b := raw.(type) {
	case map[string]any:
		return b, nil
	case []any:
		var is issues
		is.add("", "Expected object, received array")
		return nil, issuesErr(is)
	}
	return map[string]any{}, nil
}
