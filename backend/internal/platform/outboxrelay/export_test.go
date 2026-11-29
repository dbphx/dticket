package outboxrelay

// Test hooks (package outboxrelay_test).

// SetAfterProduce runs f after every produce, before the mark; a non-nil error aborts the batch there (a
// crash between produce and mark).
func (r *Relay) SetAfterProduce(f func() error) { r.afterProduce = f }

// KeepLeaseOnExit makes Run return without giving the lease back (a killed process: the lease runs out).
func (r *Relay) KeepLeaseOnExit() { r.releaseOnExit = false }

// Published is the number of records this relay produced and marked.
func (r *Relay) Published() int64 { return r.published.Load() }
