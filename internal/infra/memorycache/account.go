package memorycache

import "sync/atomic"

// account tracks one shard's byte budget: accounted bytes held by
// stored entries plus reserved bytes held by in-flight fills
// (GLOSSARY: Reservation). The sum of both is what the hard cap bounds.
//
// Every mutation happens under the shard lock, so a reservation's
// check-and-hold is atomic against all other accounting transitions.
// The counters themselves are atomic so observers (Stats, the fuzz
// invariant sampler) can read without the lock; commit ordering drops
// the reservation before charging the entry, so a lock-free observer
// only ever sees a transient under-count — never an overshoot.
type account struct {
	quota               int64
	accounted, reserved atomic.Int64
}

// total is accounted+reserved: what must stay within the quota.
func (a *account) total() int64 {
	return a.accounted.Load() + a.reserved.Load()
}
