// Tests for the optional per-shard reservation-budget safety net: fills
// that would push a shard's in-flight reservations past the budget are
// refused before any committed entry is evicted, while the hard-cap
// invariant remains absolute.
package memorycache_test

import (
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

// blockingFile holds a fill's reservation after Stat until release is
// closed, so tests can observe and exhaust a shard's reservation budget
// deterministically.
type blockingFile struct {
	content []byte
	size    int64
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingFile(n int) *blockingFile {
	return &blockingFile{
		content: value(n),
		size:    int64(n),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func fileOfSize(n int) *fakeFile {
	return &fakeFile{content: value(n), size: int64(n), errAt: -1, err: io.ErrClosedPipe}
}

func (f *blockingFile) Stat() (domain.FileStat, error) {
	return domain.FileStat{Size: f.size, ModTime: modTime}, nil
}

func (f *blockingFile) Read(p []byte) (int, error) {
	f.once.Do(func() { close(f.started) })
	<-f.release
	if len(f.content) == 0 {
		return 0, io.EOF
	}
	n := copy(p, f.content)
	f.content = f.content[n:]
	return n, nil
}

func (f *blockingFile) Seek(offset int64, whence int) (int64, error) {
	return offset, nil
}

func (f *blockingFile) Close() error { return nil }

// heldReservation is one fill blocked mid-read, holding its reservation.
type heldReservation struct {
	file   *blockingFile
	done   chan struct{}
	stored bool
	err    error
}

// startHeldReservation starts a normal Fill that reserves its bytes and
// then blocks in Read until release.
func startHeldReservation(t *testing.T, c *memorycache.Cache, key string, size int) *heldReservation {
	t.Helper()
	h := &heldReservation{file: newBlockingFile(size), done: make(chan struct{})}
	go func() {
		_, h.stored, h.err = c.Fill(key, h.file)
		close(h.done)
	}()
	select {
	case <-h.file.started:
	case <-time.After(2 * time.Second):
		t.Fatalf("held fill %q never reached its read (reservation not acquired)", key)
	}
	return h
}

func (h *heldReservation) release(t *testing.T) {
	t.Helper()
	close(h.file.release)
	select {
	case <-h.done:
	case <-time.After(2 * time.Second):
		t.Fatal("held fill did not complete after release")
	}
}

func TestReservationBudgetDisabledPreservesEvictionBehavior(t *testing.T) {
	// Ratio 0 (the default) leaves the historical reserve-before-read
	// behavior unchanged: reservations can consume nearly the whole
	// quota and the fill evicts committed entries to make room.
	c, err := memorycache.New(memorycache.Options{Cap: 4096, Shards: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, stored, err := c.Fill("hot", fileOfSize(1600)); err != nil || !stored {
		t.Fatalf("prepopulate hot: stored=%v err=%v", stored, err)
	}
	h := startHeldReservation(t, c, "mid", 1000) // 1259 reserved, total 3424

	entry, stored, err := c.Fill("cold", fileOfSize(1000))
	if err != nil || !stored || entry == nil {
		t.Fatalf("Fill cold under ratio 0: stored=%v err=%v, want stored", stored, err)
	}
	if _, ok := c.Lookup("hot"); ok {
		t.Error("hot entry still cached, want disabled-budget pressure eviction")
	}
	st := c.Stats()
	if st.Evictions == 0 {
		t.Error("evictions = 0, want pressure eviction under ratio 0")
	}
	if st.ReservationRefusals != 0 {
		t.Errorf("reservation refusals = %d, want 0 with budget disabled", st.ReservationRefusals)
	}
	h.release(t)
	if !h.stored || h.err != nil {
		t.Fatalf("held fill: stored=%v err=%v, want stored", h.stored, h.err)
	}
	if st := c.Stats(); st.ReservedBytes != 0 {
		t.Errorf("reserved bytes = %d, want 0 after release", st.ReservedBytes)
	}
}

func TestReservationBudgetRefusesBeforeEviction(t *testing.T) {
	// Quota 10000, ratio 0.25 -> 2500-byte per-shard reservation budget.
	c, err := memorycache.New(memorycache.Options{Cap: 10000, Shards: 1, MaxReservedRatio: 0.25})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, stored, err := c.Fill("hot", fileOfSize(1000)); err != nil || !stored {
		t.Fatalf("prepopulate hot: stored=%v err=%v", stored, err)
	}
	hotBytes := accountedBytes("hot", 1000)
	h := startHeldReservation(t, c, "inflight", 1900) // 2164 reserved
	inflightBytes := accountedBytes("inflight", 1900)

	entry, stored, err := c.Fill("cold", fileOfSize(500)) // 760: 2164+760 > 2500
	if err != nil || stored || entry != nil {
		t.Fatalf("Fill during exhausted budget = (%v, %v, %v), want (nil, false, nil)", entry, stored, err)
	}
	st := c.Stats()
	if st.ReservationRefusals != 1 {
		t.Errorf("reservation refusals = %d, want 1 (normal fill refusal)", st.ReservationRefusals)
	}
	if st.Entries != 1 || st.AccountedBytes != hotBytes || st.ReservedBytes != inflightBytes {
		t.Errorf("accounting after refusal: entries=%d accounted=%d reserved=%d, want 1/%d/%d",
			st.Entries, st.AccountedBytes, st.ReservedBytes, hotBytes, inflightBytes)
	}
	if st.Evictions != 0 {
		t.Errorf("evictions = %d, want 0 (budget refusal must not evict)", st.Evictions)
	}
	if _, ok := c.Lookup("hot"); !ok {
		t.Error("hot committed entry missing after budget refusal")
	}

	// The same safety net applies to FillAlways, with a distinct
	// sentinel so callers do not count a hard-cap refusal.
	entry, stored, err = c.FillAlways("forced", fileOfSize(500))
	if entry != nil || stored || !errors.Is(err, domain.ErrReservationRefused) {
		t.Fatalf("FillAlways during exhausted budget = (%v, %v, %v), want ErrReservationRefused", entry, stored, err)
	}
	if errors.Is(err, domain.ErrCapRefused) {
		t.Errorf("FillAlways budget refusal matched ErrCapRefused: %v", err)
	}
	st = c.Stats()
	if st.ReservationRefusals != 2 {
		t.Errorf("reservation refusals = %d, want 2 (forced refusal also counted)", st.ReservationRefusals)
	}
	if st.Entries != 1 || st.AccountedBytes != hotBytes || st.ReservedBytes != inflightBytes || st.Evictions != 0 {
		t.Errorf("state after forced refusal changed: %+v", st)
	}

	// Once the in-flight fill releases, the budget is available again.
	h.release(t)
	if !h.stored || h.err != nil {
		t.Fatalf("held fill: stored=%v err=%v, want stored", h.stored, h.err)
	}
	if st := c.Stats(); st.ReservedBytes != 0 {
		t.Errorf("reserved bytes = %d after release, want 0", st.ReservedBytes)
	}
	if entry, stored, err := c.Fill("cold", fileOfSize(500)); err != nil || !stored || entry == nil {
		t.Fatalf("Fill after release: stored=%v err=%v, want stored", stored, err)
	}
	if st := c.Stats(); st.ReservationRefusals != 2 {
		t.Errorf("reservation refusals = %d, want unchanged 2 after successful fill", st.ReservationRefusals)
	}
}

func TestReservationBudgetRefusesSingleNeedOverBudget(t *testing.T) {
	// A single fill whose need exceeds the enabled budget is refused even
	// with no other reservations held.
	c, err := memorycache.New(memorycache.Options{Cap: 10000, Shards: 1, MaxReservedRatio: 0.25})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, stored, err := c.Fill("hot", fileOfSize(1000)); err != nil || !stored {
		t.Fatalf("prepopulate hot: stored=%v err=%v", stored, err)
	}

	if _, stored, err := c.Fill("big", fileOfSize(3000)); err != nil || stored {
		t.Fatalf("Fill big = stored %v err %v, want budget refusal", stored, err)
	}
	if _, stored, err := c.FillAlways("big2", fileOfSize(3000)); stored || !errors.Is(err, domain.ErrReservationRefused) {
		t.Fatalf("FillAlways big2 = stored %v err %v, want ErrReservationRefused", stored, err)
	}
	st := c.Stats()
	if st.ReservationRefusals != 2 {
		t.Errorf("reservation refusals = %d, want 2", st.ReservationRefusals)
	}
	if st.Entries != 1 || st.AccountedBytes != accountedBytes("hot", 1000) || st.ReservedBytes != 0 || st.Evictions != 0 {
		t.Errorf("state after over-budget refusals = %+v, want only hot intact", st)
	}

	// need > quota stays a hard-cap refusal, not a budget refusal.
	if _, stored, err := c.Fill("huge", fileOfSize(12000)); err != nil || stored {
		t.Fatalf("Fill huge = stored %v err %v, want hard-cap refusal", stored, err)
	}
	_, stored, err := c.FillAlways("huge", fileOfSize(12000))
	if stored || !errors.Is(err, domain.ErrCapRefused) || errors.Is(err, domain.ErrReservationRefused) {
		t.Fatalf("FillAlways huge = stored %v err %v, want only ErrCapRefused", stored, err)
	}
	if st := c.Stats(); st.ReservationRefusals != 2 {
		t.Errorf("reservation refusals = %d after hard-cap refusals, want unchanged 2", st.ReservationRefusals)
	}
}

func TestReservationBudgetReleasesOnReadErrorAndGrowth(t *testing.T) {
	c, err := memorycache.New(memorycache.Options{Cap: 10000, Shards: 1, MaxReservedRatio: 0.25})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	broken := fileOfSize(2000)
	broken.errAt = 100
	if _, stored, err := c.Fill("broken", broken); err == nil || stored {
		t.Fatalf("broken fill = stored %v err %v, want read error", stored, err)
	}
	if st := c.Stats(); st.ReservedBytes != 0 || st.Entries != 0 {
		t.Errorf("after read error: reserved=%d entries=%d, want 0/0", st.ReservedBytes, st.Entries)
	}

	grown := fileOfSize(2500)
	grown.size = 2000 // stat says 2000; the file grew mid-read
	if _, stored, err := c.Fill("grown", grown); err != nil || stored {
		t.Fatalf("grown fill = stored %v err %v, want silent drop", stored, err)
	}
	if st := c.Stats(); st.ReservedBytes != 0 || st.Entries != 0 {
		t.Errorf("after grown drop: reserved=%d entries=%d, want 0/0", st.ReservedBytes, st.Entries)
	}

	if _, stored, err := c.Fill("ok", fileOfSize(2000)); err != nil || !stored {
		t.Fatalf("fill after releases: stored=%v err=%v, want stored", stored, err)
	}
	if st := c.Stats(); st.ReservedBytes != 0 || st.ReservationRefusals != 0 {
		t.Errorf("after successful fill: reserved=%d refusals=%d, want 0/0", st.ReservedBytes, st.ReservationRefusals)
	}
}

func shardForKey(key string, shards int) int {
	h := uint32(2166136261)
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return int(h % uint32(shards))
}

func keyOnShard(prefix string, shards, want int) string {
	for i := 0; ; i++ {
		key := fmt.Sprintf("%s/%d", prefix, i)
		if shardForKey(key, shards) == want {
			return key
		}
	}
}

func TestReservationBudgetAppliesPerShard(t *testing.T) {
	// 4000 bytes / 2 shards = 2000 quota; ratio 0.25 -> 500 bytes per shard.
	c, err := memorycache.New(memorycache.Options{Cap: 4000, Shards: 2, MaxReservedRatio: 0.25})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	k0 := keyOnShard("held", 2, 0)
	kSame := keyOnShard("same", 2, 0)
	kOther := keyOnShard("other", 2, 1)
	h := startHeldReservation(t, c, k0, 150)
	heldBytes := accountedBytes(k0, 150)
	if heldBytes > 500 {
		t.Fatalf("test key %q needs %d > budget 500", k0, heldBytes)
	}

	if _, stored, err := c.Fill(kSame, fileOfSize(100)); err != nil || stored {
		t.Fatalf("same-shard fill = stored %v err %v, want budget refusal", stored, err)
	}
	if _, stored, err := c.Fill(kOther, fileOfSize(100)); err != nil || !stored {
		t.Fatalf("other-shard fill = stored %v err %v, want stored (separate budget)", stored, err)
	}
	st := c.Stats()
	if st.ReservationRefusals != 1 {
		t.Errorf("reservation refusals = %d, want 1", st.ReservationRefusals)
	}
	usage := c.Usage()
	if usage[0].Reserved != heldBytes {
		t.Errorf("shard 0 reserved = %d, want %d", usage[0].Reserved, heldBytes)
	}
	if usage[1].Accounted != accountedBytes(kOther, 100) || usage[1].Reserved != 0 {
		t.Errorf("shard 1 usage = %+v, want accounted %d reserved 0",
			usage[1], accountedBytes(kOther, 100))
	}
	h.release(t)
	if st := c.Stats(); st.ReservedBytes != 0 || st.Evictions != 0 {
		t.Errorf("after release: reserved=%d evictions=%d, want 0/0", st.ReservedBytes, st.Evictions)
	}
}

func TestConcurrentFillsRespectReservationBudgetAndHardCap(t *testing.T) {
	const (
		capBytes = 4096
		shards   = 2
		quota    = capBytes / shards
		ratio    = 0.25
		budget   = int64(float64(quota) * ratio) // 512
		keys     = 200
	)
	c, err := memorycache.New(memorycache.Options{
		Cap: capBytes, Shards: shards, MaxReservedRatio: ratio,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	stop := make(chan struct{})
	breach := make(chan string, 1)
	report := func(msg string) {
		select {
		case breach <- msg:
		default:
		}
	}
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			st := c.Stats()
			if st.ReservedBytes > budget*shards {
				report(fmt.Sprintf("total reserved %d exceeds budget %d", st.ReservedBytes, budget*shards))
				return
			}
			if st.AccountedBytes+st.ReservedBytes > capBytes {
				report(fmt.Sprintf("accounted+reserved %d exceeds cap %d",
					st.AccountedBytes+st.ReservedBytes, capBytes))
				return
			}
			for i, u := range c.Usage() {
				if u.Reserved > budget {
					report(fmt.Sprintf("shard %d reserved %d exceeds budget %d", i, u.Reserved, budget))
					return
				}
				if u.Accounted+u.Reserved > quota {
					report(fmt.Sprintf("shard %d total %d exceeds quota %d", i, u.Accounted+u.Reserved, quota))
					return
				}
			}
		}
	}()

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(7, uint64(w+11)))
			for i := 0; i < 150; i++ {
				key := fmt.Sprintf("pool/%d.deb", rng.IntN(keys))
				size := 1 + rng.IntN(400)
				f := &fakeFile{content: value(size), size: int64(size), errAt: -1, err: io.ErrClosedPipe}
				var (
					stored bool
					err    error
				)
				if rng.IntN(4) == 0 {
					_, stored, err = c.FillAlways(key, f)
					if err != nil && !errors.Is(err, domain.ErrReservationRefused) {
						t.Errorf("FillAlways %s: unexpected error %v", key, err)
						return
					}
				} else {
					_, stored, err = c.Fill(key, f)
					if err != nil {
						t.Errorf("Fill %s: unexpected error %v", key, err)
						return
					}
				}
				if stored {
					_, _ = c.Lookup(key)
				}
			}
		}(w)
	}
	wg.Wait()
	close(stop)

	select {
	case msg := <-breach:
		t.Fatal(msg)
	default:
	}

	st := c.Stats()
	if st.ReservationRefusals == 0 {
		t.Error("reservation refusals = 0 under a budget-limited storm, want > 0")
	}
	if st.ReservedBytes != 0 {
		t.Errorf("reserved bytes after all fills = %d, want 0 (no leaked reservations)", st.ReservedBytes)
	}
	if st.AccountedBytes+st.ReservedBytes > capBytes {
		t.Errorf("accounted+reserved = %d exceeds cap %d", st.AccountedBytes+st.ReservedBytes, capBytes)
	}
	var actual, present int64
	for i := 0; i < keys; i++ {
		key := fmt.Sprintf("pool/%d.deb", i)
		e, ok := c.Lookup(key)
		if !ok {
			continue
		}
		present++
		actual += accountedBytes(e.Key, int64(len(e.Bytes)))
	}
	if actual != st.AccountedBytes {
		t.Errorf("accounted drift: recomputed %d from stored entries, counters say %d", actual, st.AccountedBytes)
	}
	if present != st.Entries {
		t.Errorf("entry count drift: recomputed %d present entries, counters say %d", present, st.Entries)
	}
}

func TestNewRejectsInvalidReservationRatio(t *testing.T) {
	for _, tt := range []struct {
		name  string
		ratio float64
	}{
		{"negative", -0.1},
		{"one", 1},
		{"above one", 1.5},
		{"nan", math.NaN()},
		{"positive inf", math.Inf(1)},
		{"negative inf", math.Inf(-1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := memorycache.New(memorycache.Options{
				Cap: 1 << 20, Shards: 1, MaxReservedRatio: tt.ratio,
			})
			if err == nil {
				t.Fatal("New succeeded, want validation error")
			}
			if !contains(err.Error(), "max_reserved_ratio") {
				t.Errorf("error = %q, want naming max_reserved_ratio", err)
			}
		})
	}
	for _, ratio := range []float64{0, math.Copysign(0, -1), 0.25} {
		if _, err := memorycache.New(memorycache.Options{
			Cap: 1 << 20, Shards: 1, MaxReservedRatio: ratio,
		}); err != nil {
			t.Errorf("New(ratio=%g): %v, want success", ratio, err)
		}
	}
}
