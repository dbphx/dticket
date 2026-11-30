// Command commerce is the commerce service (plan services-split Task 12): see internal/commerce/app. HTTP on
// API_PORT (default 4023: orders, payments, the seat map, risk flags), gRPC on API_GRPC_ADDR (default :9023),
// health and metrics on API_INTERNAL_ADDR (default :9020).
package main

import "github.com/dticket/backend/internal/commerce/app"

func main() { app.Main("commerce", "") }
