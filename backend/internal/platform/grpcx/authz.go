package grpcx

import "strings"

// Allowlist is who may call what between dticket services (plan "gRPC rules": map[fullMethod][]caller,
// "/pkg.Service/*" covers every method of a service). The server checks the client certificate's SAN in
// prod and the x-dticket-caller header in dev (dev only logs a refusal). The health and reflection
// services are always allowed. Services pass it as ServerOptions.Authz.
var Allowlist = map[string][]string{
	"/dticket.commerce.v1.SaleControlService/*":    {"catalog"},
	"/dticket.commerce.v1.SaleStateService/*":      {"catalog"},
	"/dticket.commerce.v1.InventoryAdminService/*": {"catalog"},
	"/dticket.commerce.v1.ReportService/*":         {"catalog"},
	"/dticket.commerce.v1.OrderQueryService/*":     {"notification"},
	"/dticket.identity.v1.ProfileService/*":        {"commerce", "waiting-room"}, // catalog, notification never call identity (final review M3)
	"/dticket.identity.v1.CustomerAdminService/*":  {"commerce", "waiting-room"},
}

// alwaysAllowed are the services every caller (probes, grpcurl in dev) may use.
var alwaysAllowed = []string{"/grpc.health.v1.Health/", "/grpc.reflection.v1.ServerReflection/", "/grpc.reflection.v1alpha.ServerReflection/"}

func isInfraMethod(fullMethod string) bool {
	for _, p := range alwaysAllowed {
		if strings.HasPrefix(fullMethod, p) {
			return true
		}
	}
	return false
}

// allowed reports whether caller may call fullMethod ("/pkg.Service/Method") under authz.
func allowed(authz map[string][]string, fullMethod, caller string) bool {
	if isInfraMethod(fullMethod) {
		return true
	}
	if caller == "" {
		return false
	}
	callers, ok := authz[fullMethod]
	if !ok {
		if i := strings.LastIndexByte(fullMethod, '/'); i > 0 {
			callers = authz[fullMethod[:i]+"/*"]
		}
	}
	for _, c := range callers {
		if c == caller {
			return true
		}
	}
	return false
}
