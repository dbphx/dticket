package platform

import "strings"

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
