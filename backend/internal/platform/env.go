package platform

import (
	"fmt"
	"strings"
)

func normEnv(v string) string { return strings.ToLower(strings.TrimSpace(v)) }

// IsDevelopment is the one production switch of every binary (api, queue): APP_ENV is explicitly
// development or test (trimmed, any case) and NODE_ENV is not production. Dev conveniences (mock adapters,
// dev identity routes, insecure cookies, mock staff auth) are accepted only then.
func IsDevelopment(env map[string]string) bool {
	app := normEnv(env["APP_ENV"])
	return (app == "development" || app == "test") && normEnv(env["NODE_ENV"]) != "production"
}

// IsProduction fails closed: anything that is not explicitly development / test is production.
func IsProduction(env map[string]string) bool { return !IsDevelopment(env) }

// RemovedMode is the startup error of a configuration value removed with database-per-service (GO-API-147):
// name=value read or wrote another service's schema, which lives in another database now.
func RemovedMode(name, value string) error {
	return fmt.Errorf("%s=%s was removed with database-per-service (GO-API-147): services read each other only "+
		"through their projections; rollback = previous image (docs/system/operations.md)", name, value)
}
