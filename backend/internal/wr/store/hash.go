package store

import (
	"strconv"

	"github.com/dticket/backend/internal/wr/core"
)

// Hash fields are strings; '' = null, booleans '1'/'0' (same encoding as store.ts).

func fmtInt(v int64) string     { return strconv.FormatInt(v, 10) }
func fmtFloat(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
func fmtBool(v bool) string {
	if v {
		return "1"
	}
	return "0"
}
func optStr(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
func optNum(v *int64) string {
	if v == nil {
		return ""
	}
	return fmtInt(*v)
}
func parseOptNum(v string) *int64 {
	if v == "" {
		return nil
	}
	n := toInt(v)
	return &n
}
func parseOptStr(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// toInt is JS Number() truncated to an integer: unparsable → 0.
func toInt(s string) int64 {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return int64(f)
}

func toFloat(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// CfgToHash is cfgToHash: every cfg field as a Redis hash field.
func CfgToHash(c WrCfg) map[string]string {
	return map[string]string{
		"state": string(c.State), "sessionId": c.SessionID, "epoch": fmtInt(c.Epoch), "gen": fmtInt(c.Gen),
		"version": fmtInt(c.Version), "rate": fmtFloat(c.Rate), "burst": fmtFloat(c.Burst),
		"maxActive": fmtInt(c.MaxActive), "holdRate": fmtFloat(c.HoldRate), "holdBudget": fmtInt(c.HoldBudget),
		"admissionTtlS": fmtInt(c.AdmissionTtlS), "redeemWindowS": fmtInt(c.RedeemWindowS),
		"brakeFactor": fmtFloat(c.BrakeFactor), "hardPause": fmtBool(c.HardPause), "autoBrake": fmtBool(c.AutoBrake),
		"requirePhoneVerified": fmtBool(c.RequirePhoneVerified), "turnstileMode": c.TurnstileMode,
		"messageVi": optStr(c.MessageVi), "messageEn": optStr(c.MessageEn),
		"opensAt": fmtInt(c.OpensAt), "prequeueAt": fmtInt(c.PrequeueAt), "closesAt": optNum(c.ClosesAt),
		"autoHardPausedAt": optNum(c.AutoHardPausedAt),
	}
}

// HashToCfg is hashToCfg. autoBrake defaults to true when absent; turnstileMode to "managed".
func HashToCfg(h map[string]string) WrCfg {
	mode := "managed"
	if h["turnstileMode"] == "strict" {
		mode = "strict"
	}
	return WrCfg{
		State: core.WrState(h["state"]), SessionID: h["sessionId"], Epoch: toInt(h["epoch"]), Gen: toInt(h["gen"]),
		Version: toInt(h["version"]), Rate: toFloat(h["rate"]), Burst: toFloat(h["burst"]),
		MaxActive: toInt(h["maxActive"]), HoldRate: toFloat(h["holdRate"]), HoldBudget: toInt(h["holdBudget"]),
		AdmissionTtlS: toInt(h["admissionTtlS"]), RedeemWindowS: toInt(h["redeemWindowS"]),
		BrakeFactor: toFloat(h["brakeFactor"]), HardPause: h["hardPause"] == "1", AutoBrake: h["autoBrake"] != "0",
		RequirePhoneVerified: h["requirePhoneVerified"] == "1", TurnstileMode: mode,
		MessageVi: parseOptStr(h["messageVi"]), MessageEn: parseOptStr(h["messageEn"]),
		OpensAt: toInt(h["opensAt"]), PrequeueAt: toInt(h["prequeueAt"]), ClosesAt: parseOptNum(h["closesAt"]),
		AutoHardPausedAt: parseOptNum(h["autoHardPausedAt"]),
	}
}

// EntryToHash is entryToHash. UpdatedAt is left out: touch (common.lua) owns the stamp.
func EntryToHash(e Entry) map[string]string {
	return map[string]string{
		"seq": optNum(e.Seq), "status": string(e.Status), "firstTryAt": optNum(e.FirstTryAt), "jti": optStr(e.Jti),
		"admExp": optNum(e.AdmExp), "admJwt": optStr(e.AdmJwt), "holdsUsed": fmtInt(e.HoldsUsed),
	}
}

func hashToEntry(h map[string]string) Entry {
	return Entry{
		Seq: parseOptNum(h["seq"]), Status: core.EntryStatus(h["status"]), FirstTryAt: parseOptNum(h["firstTryAt"]),
		Jti: parseOptStr(h["jti"]), AdmExp: parseOptNum(h["admExp"]), AdmJwt: parseOptStr(h["admJwt"]),
		HoldsUsed: toInt(h["holdsUsed"]), UpdatedAt: toInt(h["updatedAt"]),
	}
}

// entryFields is the order of entry_reply in Lua: [kind, ...fields].
var entryFields = [...]string{"seq", "status", "firstTryAt", "jti", "admExp", "admJwt", "holdsUsed", "updatedAt"}

func entryFromReply(r []string) Entry {
	h := make(map[string]string, len(entryFields))
	for i, f := range entryFields {
		if i+1 < len(r) {
			h[f] = r[i+1]
		}
	}
	return hashToEntry(h)
}

// flatten turns a field map into HSET-style k, v, k, v … args.
func flatten(m map[string]string) []any {
	out := make([]any, 0, len(m)*2)
	for k, v := range m {
		out = append(out, k, v)
	}
	return out
}
