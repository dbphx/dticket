// Command api is the deprecated name of cmd/commerce (plan services-split Task 12): the same process, kept for
// one release so that deployments and scripts that start backend/bin/api keep working. It logs a WARN at
// startup. Removed in Task 17.
package main

import "github.com/dticket/backend/internal/commerce/app"

func main() {
	app.Main("api", "cmd/api is deprecated: run cmd/commerce (the same service); this alias goes in the next release")
}
