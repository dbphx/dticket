package store

import (
	"embed"
	"fmt"
	"strings"

	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/contracts/wrredis"
)

// The Lua files in lua/ are the store's own (Go only since the TS service was retired); hold_budget.lua of the
// shared Redis contract (internal/contracts/wrredis, run by commerce's guard) writes to the same e:{cid} hash,
// so keep the two in step.
//
//go:embed lua/*.lua
var luaFS embed.FS

type scriptName string

const (
	wrJoin               scriptName = "wrJoin"
	wrRedeem             scriptName = "wrRedeem"
	wrCommitAdmission    scriptName = "wrCommitAdmission"
	wrRollbackAdmission  scriptName = "wrRollbackAdmission"
	wrRestoreEntry       scriptName = "wrRestoreEntry"
	wrLeave              scriptName = "wrLeave"
	wrRenewLeader        scriptName = "wrRenewLeader"
	wrWriteCfg           scriptName = "wrWriteCfg"
	wrAdvance            scriptName = "wrAdvance"
	wrSealPrequeue       scriptName = "wrSealPrequeue"
	wrCounters           scriptName = "wrCounters"
	wrPatchCfg           scriptName = "wrPatchCfg"
	wrTransition         scriptName = "wrTransition"
	wrPruneActive        scriptName = "wrPruneActive"
	wrSetCeiling         scriptName = "wrSetCeiling"
	wrWriteStatus        scriptName = "wrWriteStatus"
	wrAssignOpen         scriptName = "wrAssignOpen"
	wrResumeSeal         scriptName = "wrResumeSeal"
	wrReserveOverflow    scriptName = "wrReserveOverflow"
	wrFinishOpening      scriptName = "wrFinishOpening"
	wrForceState         scriptName = "wrForceState"
	wrUnlinkKeys         scriptName = "wrUnlinkKeys"
	wrSeedSession        scriptName = "wrSeedSession"
	wrSetBoot            scriptName = "wrSetBoot"
	wrOpenLock           scriptName = "wrOpenLock"
	wrRestoreCounters    scriptName = "wrRestoreCounters"
	wrRestorePassed      scriptName = "wrRestorePassed"
	wrRestoreEntries     scriptName = "wrRestoreEntries"
	wrRestoreAdmissions  scriptName = "wrRestoreAdmissions"
	wrRestoreRevocations scriptName = "wrRestoreRevocations"
	wrCompareDel         scriptName = "wrCompareDel"
	wrSettleAdmission    scriptName = "wrSettleAdmission"
	wrReleaseReservation scriptName = "wrReleaseReservation"
	wrRevokeCustomer     scriptName = "wrRevokeCustomer"
	wrReleaseActive      scriptName = "wrReleaseActive"
	wrSetTouchedCursor   scriptName = "wrSetTouchedCursor"
	wrReleaseAdmission   scriptName = "wrReleaseAdmission"
	wrSyncCarried        scriptName = "wrSyncCarried"
	wrClearCarried       scriptName = "wrClearCarried"
	wrPruneLine          scriptName = "wrPruneLine"
)

// scriptFiles maps each script to its file in lua/ (the KEYS count is implied by the keys slice passed to
// each call).
var scriptFiles = map[scriptName]string{
	wrJoin: "join", wrRedeem: "redeem", wrCommitAdmission: "commit_admission",
	wrRollbackAdmission: "rollback_admission", wrRestoreEntry: "restore_entry", wrLeave: "leave",
	wrRenewLeader: "leader", wrWriteCfg: "write_cfg", wrAdvance: "advance", wrSealPrequeue: "seal_prequeue",
	wrCounters: "counters", wrPatchCfg: "patch_cfg", wrTransition: "transition", wrPruneActive: "prune_active",
	wrSetCeiling: "set_ceiling", wrWriteStatus: "write_status", wrAssignOpen: "assign_open",
	wrResumeSeal: "resume_seal", wrReserveOverflow: "reserve_overflow", wrFinishOpening: "finish_opening",
	wrForceState: "force_state", wrUnlinkKeys: "unlink_keys", wrSeedSession: "seed_session",
	wrSetBoot: "set_boot", wrOpenLock: "open_lock", wrRestoreCounters: "restore_counters",
	wrRestorePassed: "restore_passed", wrRestoreEntries: "restore_entries",
	wrRestoreAdmissions: "restore_admissions", wrRestoreRevocations: "restore_revocations",
	wrCompareDel: "compare_del", wrSettleAdmission: "settle_admission",
	wrReleaseReservation: "release_reservation", wrRevokeCustomer: "revoke_customer",
	wrReleaseActive: "release_active", wrSetTouchedCursor: "set_touched_cursor",
	wrReleaseAdmission: "release_admission", wrSyncCarried: "sync_carried", wrClearCarried: "clear_carried",
	wrPruneLine: "prune_line",
}

func readLua(name string) string {
	b, err := luaFS.ReadFile("lua/" + name + ".lua")
	if err != nil {
		panic(fmt.Sprintf("store: embedded lua/%s.lua: %v", name, err))
	}
	return string(b)
}

// scripts is built once: common.lua + "\n" + body.
var scripts = func() map[scriptName]*redis.Script {
	common := readLua("common")
	m := make(map[scriptName]*redis.Script, len(scriptFiles))
	for name, file := range scriptFiles {
		m[name] = redis.NewScript(common + "\n" + readLua(file))
	}
	return m
}()

// ContractScripts are the shared scripts of the Redis contract (internal/contracts/wrredis) whose writes this
// store's scripts read (hold_budget.lua: e:{cid}.holdsUsed / lastHoldAt / lastHoldJti, reset by redeem.lua and
// restored by restore_entries.lua). The store and the guard take them from the one contract package, so both
// sides run the same SHA (TestStoreLoadsContractScripts, guard TestGuardLoadsContractScripts).
func ContractScripts() map[string]*redis.Script { return wrredis.Scripts() }

func isNoScript(err error) bool { return err != nil && strings.HasPrefix(err.Error(), "NOSCRIPT") }
