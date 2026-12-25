package httpapi

import (
	"bytes"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

// budgetConfig is a one-shard 1MiB cache with a 0.1 reservation budget:
// floor(1048576 * 0.1) = 104857 bytes allowed in flight per shard.
// Holding a 104500-byte fill reserves 104764 bytes (key + value + 256
// overhead), leaving 93 bytes — below every fixture fill — so new fills
// are refused before evicting committed entries.
const budgetConfig = `
cache:
  max_size: 1MiB
  max_entry_size: 512KiB
  shards: 1
  max_reserved_ratio: 0.1
`
const budgetHoldSize = 104500
const budgetHoldKey = "hold.bin"

func budgetHoldNeed() int64 {
	return accountedFor(budgetHoldKey, budgetHoldSize)
}

// budgetBlockingFile holds a fill's reservation in Read until release.
type budgetBlockingFile struct {
	content []byte
	size    int64
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBudgetBlockingFile(n int) *budgetBlockingFile {
	return &budgetBlockingFile{
		content: bytes.Repeat([]byte("h"), n),
		size:    int64(n),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (f *budgetBlockingFile) Stat() (domain.FileStat, error) {
	return domain.FileStat{Size: f.size, ModTime: time.Unix(1_700_000_000, 0).UTC()}, nil
}

func (f *budgetBlockingFile) Read(p []byte) (int, error) {
	f.once.Do(func() { close(f.started) })
	<-f.release
	if len(f.content) == 0 {
		return 0, io.EOF
	}
	n := copy(p, f.content)
	f.content = f.content[n:]
	return n, nil
}

func (f *budgetBlockingFile) Seek(int64, int) (int64, error) { return 0, nil }
func (f *budgetBlockingFile) Close() error                   { return nil }

type budgetHold struct {
	file   *budgetBlockingFile
	done   chan struct{}
	stored bool
	err    error
}

func startBudgetHold(t *testing.T, c *memorycache.Cache, key string, size int) *budgetHold {
	t.Helper()
	h := &budgetHold{file: newBudgetBlockingFile(size), done: make(chan struct{})}
	go func() {
		_, h.stored, h.err = c.Fill(key, h.file)
		close(h.done)
	}()
	select {
	case <-h.file.started:
	case <-time.After(2 * time.Second):
		t.Fatalf("held fill %q never reached its read", key)
	}
	return h
}

func (h *budgetHold) release(t *testing.T) {
	t.Helper()
	close(h.file.release)
	select {
	case <-h.done:
	case <-time.After(2 * time.Second):
		t.Fatal("held fill did not complete after release")
	}
	if !h.stored || h.err != nil {
		t.Fatalf("held fill after release: stored=%v err=%v, want stored", h.stored, h.err)
	}
}

func TestReservationBudgetPreservesHotEntryAndRefusesFills(t *testing.T) {
	f := newAdminFixture(t, budgetConfig)

	// Seed a committed hot entry.
	resp, body := mainGet(t, f, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" || body != fileContent() {
		t.Fatalf("seed /file.txt: status %q len %d, want MISS of %d", got, len(body), fileSize)
	}
	hotAccounted := accountedFor("file.txt", fileSize)

	hold := startBudgetHold(t, f.cache, budgetHoldKey, budgetHoldSize)
	holdNeed := budgetHoldNeed()
	if st := f.cache.Stats(); st.ReservedBytes != holdNeed {
		t.Fatalf("reserved bytes = %d, want held %d", st.ReservedBytes, holdNeed)
	}

	// The committed hot entry keeps serving HITs while the budget is full.
	resp, body = mainGet(t, f, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" || body != fileContent() {
		t.Fatalf("hot /file.txt: status %q len %d, want HIT of %d", got, len(body), fileSize)
	}

	// An uncached miss needing more than the remaining budget streams
	// BYPASS (HTTP 200, no 500) and does not evict the hot entry.
	resp, body = mainGet(t, f, "/sub/nested.txt")
	if resp.StatusCode != 200 {
		t.Fatalf("refused miss status = %d, want 200 (no HTTP error)", resp.StatusCode)
	}
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("refused miss Cached-Status = %q, want BYPASS", got)
	}
	if body != "nested content" {
		t.Fatalf("refused miss body = %q, want origin bytes", body)
	}

	st := f.cache.Stats()
	if st.ReservationRefusals != 1 {
		t.Errorf("reservation refusals = %d, want 1", st.ReservationRefusals)
	}
	if st.Entries != 1 || st.AccountedBytes != hotAccounted {
		t.Errorf("entries/accounted = %d/%d, want hot-only 1/%d", st.Entries, st.AccountedBytes, hotAccounted)
	}
	if st.ReservedBytes != holdNeed {
		t.Errorf("reserved bytes = %d, want held %d", st.ReservedBytes, holdNeed)
	}
	if st.Evictions != 0 {
		t.Errorf("evictions = %d, want 0 (refusal must not evict committed entries)", st.Evictions)
	}
	if _, ok := f.cache.Lookup("sub/nested.txt"); ok {
		t.Error("refused miss was stored, want not stored")
	}
	if _, ok := f.cache.Lookup("file.txt"); !ok {
		t.Error("hot entry missing after refused miss")
	}

	// /api/stats and /metrics expose the same refusal count and reserved bytes.
	resp, body = adminGet(t, f.admin.URL+"/api/stats")
	if resp.StatusCode != 200 {
		t.Fatalf("/api/stats status = %d, want 200", resp.StatusCode)
	}
	var stats struct {
		Entries            int64 `json:"entries"`
		ReservedBytes      int64 `json:"reserved_bytes"`
		ReservationRefused int64 `json:"reservation_refused"`
	}
	decodeJSON(t, "/api/stats", body, &stats)
	if stats.ReservationRefused != 1 {
		t.Errorf("/api/stats reservation_refused = %d, want 1", stats.ReservationRefused)
	}
	if stats.Entries != 1 || stats.ReservedBytes != holdNeed {
		t.Errorf("/api/stats entries/reserved = %d/%d, want 1/%d", stats.Entries, stats.ReservedBytes, holdNeed)
	}
	resp, body = adminGet(t, f.admin.URL+"/metrics")
	if resp.StatusCode != 200 {
		t.Fatalf("/metrics status = %d, want 200", resp.StatusCode)
	}
	m := parseExposition(t, body)
	if got := m["cached_reservation_refused_total"]; got != 1 {
		t.Errorf("cached_reservation_refused_total = %v, want 1 (matching /api/stats)", got)
	}
	if got := m[`cached_reserved_bytes`]; got != float64(holdNeed) {
		t.Errorf("cached_reserved_bytes = %v, want %d", got, holdNeed)
	}

	// Releasing the in-flight reservation restores budget for new fills.
	hold.release(t)
	if st := f.cache.Stats(); st.ReservedBytes != 0 {
		t.Errorf("reserved bytes = %d after release, want 0", st.ReservedBytes)
	}
	resp, body = mainGet(t, f, "/sub/nested.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" || body != "nested content" {
		t.Fatalf("post-release /sub/nested.txt: status %q, want MISS; body %q", got, body)
	}
}

func TestReservationBudgetRefusesAsyncAndListingFills(t *testing.T) {
	f := newAdminFixture(t, budgetConfig+`
  sync_fill_max: 1KiB
`)
	// Seed file.txt synchronously (1000 bytes <= 1KiB cutoff).
	resp, body := mainGet(t, f, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" || body != fileContent() {
		t.Fatalf("seed /file.txt: status %q len %d, want MISS", got, len(body))
	}
	hotAccounted := accountedFor("file.txt", fileSize)
	hold := startBudgetHold(t, f.cache, budgetHoldKey, budgetHoldSize)
	holdNeed := budgetHoldNeed()

	// big.bin is above sync_fill_max: the request streams BYPASS and the
	// background loader's reservation is refused by the budget without
	// storing or evicting anything.
	resp, body = mainGet(t, f, "/big.bin")
	if resp.StatusCode != 200 {
		t.Fatalf("/big.bin status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("/big.bin Cached-Status = %q, want BYPASS", got)
	}
	if len(body) != bigSize {
		t.Fatalf("/big.bin body len = %d, want %d", len(body), bigSize)
	}
	pollUntil(t, 2*time.Second, "async loader did not finish its refused fill", func() bool {
		st := f.cache.Stats()
		return st.AsyncFills == 1 && st.ReservationRefusals == 1
	})
	st := f.cache.Stats()
	if st.Entries != 1 || st.AccountedBytes != hotAccounted {
		t.Errorf("after async refusal: entries/accounted = %d/%d, want hot-only 1/%d",
			st.Entries, st.AccountedBytes, hotAccounted)
	}
	if st.ReservedBytes != holdNeed || st.Evictions != 0 {
		t.Errorf("after async refusal: reserved=%d evictions=%d, want %d/0",
			st.ReservedBytes, st.Evictions, holdNeed)
	}
	if _, ok := f.cache.Lookup("big.bin"); ok {
		t.Error("async loader stored big.bin despite exhausted budget")
	}

	// Directory-listing fills go through the same pipeline: the listing
	// is generated and served BYPASS without being stored or evicting.
	resp, body = mainGet(t, f, "/sub/")
	if resp.StatusCode != 200 {
		t.Fatalf("/sub/ status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("/sub/ Cached-Status = %q, want BYPASS", got)
	}
	if body == "" {
		t.Fatal("/sub/ listing body empty, want rendered listing")
	}
	st = f.cache.Stats()
	if st.ReservationRefusals != 2 {
		t.Errorf("reservation refusals = %d, want 2 after async + listing", st.ReservationRefusals)
	}
	if st.Entries != 1 || st.AccountedBytes != hotAccounted || st.ReservedBytes != holdNeed || st.Evictions != 0 {
		t.Errorf("after listing refusal: %+v, want hot-only state unchanged", st)
	}
	if _, ok := f.cache.Lookup(domain.ListingKey("sub")); ok {
		t.Error("listing was stored despite exhausted budget")
	}
	hold.release(t)
}

func TestReservationBudgetFillAlwaysFallsBackToBypass(t *testing.T) {
	f := newAdminFixture(t, budgetConfig+`
rules:
  - match: { path_suffix: .bin }
    cache: always
`)
	hold := startBudgetHold(t, f.cache, budgetHoldKey, budgetHoldSize)
	holdNeed := budgetHoldNeed()

	resp, body := mainGet(t, f, "/file.bin")
	if resp.StatusCode != 200 {
		t.Fatalf("FillAlways budget refusal status = %d, want 200 (no HTTP 500)", resp.StatusCode)
	}
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("FillAlways budget refusal Cached-Status = %q, want BYPASS", got)
	}
	if body != "\x00binary\x1fcontent" {
		t.Fatalf("FillAlways fallback body = %q, want origin bytes", body)
	}
	st := f.cache.Stats()
	if st.ReservationRefusals != 1 {
		t.Errorf("reservation refusals = %d, want 1", st.ReservationRefusals)
	}
	if st.RuleAlwaysCapRefusals != 0 {
		t.Errorf("always cap refusals = %d, want 0 (budget refusal is not a hard-cap refusal)", st.RuleAlwaysCapRefusals)
	}
	if st.RuleForcedAdmissions != 0 {
		t.Errorf("forced admissions = %d, want 0", st.RuleForcedAdmissions)
	}
	if st.Entries != 0 || st.AccountedBytes != 0 || st.ReservedBytes != holdNeed || st.Evictions != 0 {
		t.Errorf("state after FillAlways budget refusal: %+v, want empty committed state with reservation %d",
			st, holdNeed)
	}
	if _, ok := f.cache.Lookup("file.bin"); ok {
		t.Error("fill always stored file.bin despite budget refusal")
	}
	hold.release(t)
}

func TestAdminConfigIncludesMaxReservedRatio(t *testing.T) {
	for _, tt := range []struct {
		name   string
		config string
		want   float64
	}{
		{"default disabled", "", 0},
		{"configured", "cache:\n  max_reserved_ratio: 0.25\n", 0.25},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newAdminFixture(t, tt.config)
			resp, body := adminGet(t, f.admin.URL+"/api/config")
			if resp.StatusCode != 200 {
				t.Fatalf("/api/config status = %d, want 200", resp.StatusCode)
			}
			var dump struct {
				Cache struct {
					MaxReservedRatio float64 `json:"max_reserved_ratio"`
				} `json:"cache"`
			}
			decodeJSON(t, "/api/config", body, &dump)
			if dump.Cache.MaxReservedRatio != tt.want {
				t.Errorf("cache.max_reserved_ratio = %g, want %g", dump.Cache.MaxReservedRatio, tt.want)
			}
		})
	}
}
