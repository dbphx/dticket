package wrredis

import (
	"embed"
	"fmt"

	"github.com/redis/go-redis/v9"
)

// The Lua both sides depend on. hold_budget.lua (valve 2, spec 06 §7.9 steps 5–6) is run by the guard in
// commerce and writes holdsUsed / lastHoldAt / lastHoldJti to the queue's e:{cid} hash, which the waiting
// room's own Lua (wr/store, its redeem / restore scripts) reads and resets: a change here must keep those in
// step.
//
//go:embed lua/*.lua
var luaFS embed.FS

// shared lists the scripts of lua/ by name (file name without .lua).
var shared = []string{"hold_budget"}

var scripts = func() map[string]*redis.Script {
	m := make(map[string]*redis.Script, len(shared))
	for _, name := range shared {
		m[name] = redis.NewScript(Source(name))
	}
	return m
}()

// HoldBudget is hold_budget.lua.
var HoldBudget = scripts["hold_budget"]

// Source is the embedded source of the shared script name (panics on an unknown name: a build-time bug).
func Source(name string) string {
	b, err := luaFS.ReadFile("lua/" + name + ".lua")
	if err != nil {
		panic(fmt.Sprintf("wrredis: embedded lua/%s.lua: %v", name, err))
	}
	return string(b)
}

// Scripts returns every shared script by name (a copy of the map; the scripts themselves are shared).
func Scripts() map[string]*redis.Script {
	out := make(map[string]*redis.Script, len(scripts))
	for k, v := range scripts {
		out[k] = v
	}
	return out
}
