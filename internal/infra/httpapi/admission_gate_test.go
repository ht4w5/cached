package httpapi

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// gateClock is a deterministic clock for the admin fixture's gate.
type gateClock struct {
	nano atomic.Int64
}

func newGateClock(t time.Time) *gateClock {
	c := &gateClock{}
	c.nano.Store(t.UnixNano())
	return c
}

func (c *gateClock) Now() time.Time          { return time.Unix(0, c.nano.Load()) }
func (c *gateClock) Advance(d time.Duration) { c.nano.Add(int64(d)) }

func TestMinimumAccessGateFileSequence(t *testing.T) {
	// With min_accesses 2: request 1 streams BYPASS (no fill, no
	// reservation), request 2 fills and serves MISS, request 3 HITs.
	srv, src, cache := newCachedServer(t, cacheOptions{
		cap:          1 << 20,
		maxEntrySize: 1 << 30,
		shards:       32,
		minAccesses:  2,
		accessWindow: time.Hour,
	})

	resp, body := get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("request 1 Cached-Status = %q, want BYPASS", got)
	}
	if string(body) != fileContent() {
		t.Fatalf("request 1 body = %d bytes, want the origin bytes", len(body))
	}
	st := cache.Stats()
	if st.AdmissionGated != 1 || st.Bypasses != 1 || st.Misses != 0 || st.Hits != 0 {
		t.Errorf("after request 1 decisions = gated %d bypass %d miss %d hit %d, want 1/1/0/0",
			st.AdmissionGated, st.Bypasses, st.Misses, st.Hits)
	}
	if st.Entries != 0 || st.AccountedBytes != 0 || st.ReservedBytes != 0 || st.SyncFills != 0 || st.AsyncFills != 0 {
		t.Errorf("after request 1 cache = entries %d accounted %d reserved %d fills %d/%d, want no fill work",
			st.Entries, st.AccountedBytes, st.ReservedBytes, st.SyncFills, st.AsyncFills)
	}
	if st.BytesServedFromDisk != fileSize || st.BytesServedFromCache != 0 {
		t.Errorf("after request 1 bytes = cache %d disk %d, want 0/%d",
			st.BytesServedFromCache, st.BytesServedFromDisk, fileSize)
	}
	if opens := src.opens.Load(); opens != 1 {
		t.Errorf("after request 1 origin opens = %d, want 1 (stream only)", opens)
	}
	if st.RuleNeverBypasses != 0 || st.RuleForcedAdmissions != 0 || st.RuleForcedFills != 0 || st.RuleAlwaysCapRefusals != 0 {
		t.Errorf("after request 1 rule decisions changed: %+v", st)
	}

	resp, body = get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("request 2 Cached-Status = %q, want MISS", got)
	}
	if len(body) != fileSize {
		t.Fatalf("request 2 body = %d bytes, want %d", len(body), fileSize)
	}
	st = cache.Stats()
	if st.Entries != 1 || st.Misses != 1 || st.Bypasses != 1 || st.SyncFills != 1 || st.AdmissionGated != 1 {
		t.Errorf("after request 2 stats = entries %d miss %d bypass %d syncfills %d gated %d, want 1/1/1/1/1",
			st.Entries, st.Misses, st.Bypasses, st.SyncFills, st.AdmissionGated)
	}

	resp, body = get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("request 3 Cached-Status = %q, want HIT", got)
	}
	if len(body) != fileSize {
		t.Fatalf("request 3 body = %d bytes, want %d", len(body), fileSize)
	}
	st = cache.Stats()
	if st.Hits != 1 || st.Misses != 1 || st.Bypasses != 1 || st.Entries != 1 || st.AdmissionGated != 1 {
		t.Errorf("after request 3 stats = hits %d miss %d bypass %d entries %d gated %d, want 1/1/1/1/1",
			st.Hits, st.Misses, st.Bypasses, st.Entries, st.AdmissionGated)
	}
	if st.BytesServedFromCache != 2*fileSize || st.BytesServedFromDisk != fileSize {
		t.Errorf("bytes = cache %d disk %d, want %d/%d",
			st.BytesServedFromCache, st.BytesServedFromDisk, 2*fileSize, fileSize)
	}
}

func TestMinimumAccessGateAsyncNoLoaderBeforeThreshold(t *testing.T) {
	// big.bin is above sync_fill_max, so once admitted it fills in the
	// background. The first (below-threshold) request must not spawn a
	// loader or reserve bytes; the second opens the gate and spawns the
	// loader while streaming; the third HITs once the loader commits.
	srv, src, cache, _ := newCachedServerFS(t, cacheOptions{
		cap:          16 << 20, // 512KiB per shard clears the 256KiB file
		maxEntrySize: 1 << 30,
		syncFillMax:  1024,
		shards:       32,
		minAccesses:  2,
		accessWindow: time.Hour,
	})

	resp, body := get(t, srv, "/big.bin")
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("request 1 Cached-Status = %q, want BYPASS", got)
	}
	if len(body) != bigSize {
		t.Fatalf("request 1 body = %d bytes, want %d", len(body), bigSize)
	}
	st := cache.Stats()
	if st.AdmissionGated != 1 || st.AsyncFills != 0 || st.SyncFills != 0 {
		t.Errorf("after request 1: gated %d asyncfills %d syncfills %d, want 1/0/0",
			st.AdmissionGated, st.AsyncFills, st.SyncFills)
	}
	if st.Entries != 0 || st.AccountedBytes != 0 || st.ReservedBytes != 0 {
		t.Errorf("after request 1: entries %d accounted %d reserved %d, want no fill work",
			st.Entries, st.AccountedBytes, st.ReservedBytes)
	}
	if opens := src.opens.Load(); opens != 1 {
		t.Errorf("after request 1 origin opens = %d, want 1 (stream only; no loader)", opens)
	}

	resp, body = get(t, srv, "/big.bin")
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("request 2 Cached-Status = %q, want BYPASS (async fill in flight)", got)
	}
	if len(body) != bigSize {
		t.Fatalf("request 2 body = %d bytes, want %d", len(body), bigSize)
	}
	pollUntil(t, 2*time.Second, "async loader never stored big.bin", func() bool {
		return cache.Stats().Entries == 1
	})
	if st := cache.Stats(); st.AsyncFills != 1 || st.AdmissionGated != 1 {
		t.Errorf("after loader: asyncfills %d gated %d, want 1/1", st.AsyncFills, st.AdmissionGated)
	}

	resp, body = get(t, srv, "/big.bin")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("request 3 Cached-Status = %q, want HIT", got)
	}
	if len(body) != bigSize {
		t.Fatalf("request 3 body = %d bytes, want %d", len(body), bigSize)
	}
	st = cache.Stats()
	if st.Hits != 1 || st.Bypasses != 2 || st.AsyncFills != 1 || st.Entries != 1 || st.AdmissionGated != 1 {
		t.Errorf("final stats = hits %d bypass %d asyncfills %d entries %d gated %d, want 1/2/1/1/1",
			st.Hits, st.Bypasses, st.AsyncFills, st.Entries, st.AdmissionGated)
	}
}

func TestMinimumAccessGateDisabledThresholds(t *testing.T) {
	for _, min := range []int{0, 1} {
		t.Run(fmt.Sprintf("min_accesses=%d", min), func(t *testing.T) {
			srv, _, cache := newCachedServer(t, cacheOptions{
				cap:          1 << 20,
				maxEntrySize: 1 << 30,
				shards:       32,
				minAccesses:  min,
				accessWindow: time.Hour,
			})
			resp, _ := get(t, srv, "/file.txt")
			if got := resp.Header.Get("Cached-Status"); got != "MISS" {
				t.Fatalf("min_accesses=%d first request Cached-Status = %q, want MISS", min, got)
			}
			if st := cache.Stats(); st.AdmissionGated != 0 || st.Misses != 1 {
				t.Errorf("min_accesses=%d stats = gated %d miss %d, want 0/1", min, st.AdmissionGated, st.Misses)
			}
		})
	}
}

func TestMinimumAccessGateRuleInteractions(t *testing.T) {
	t.Run("cache never untouched", func(t *testing.T) {
		f := newAdminFixture(t, `
cache:
  max_size: 1MiB
  max_entry_size: 1MiB
  min_accesses: 2
  access_window: 1h
rules:
  - match: { path_suffix: .bin }
    cache: never
`)
		for i := 0; i < 2; i++ {
			resp, body := mainGet(t, f, "/file.bin")
			if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
				t.Fatalf("GET %d Cached-Status = %q, want BYPASS", i+1, got)
			}
			if len(body) != 15 {
				t.Fatalf("GET %d body len = %d, want 15", i+1, len(body))
			}
		}
		st := f.cache.Stats()
		if st.RuleNeverBypasses != 2 || st.AdmissionGated != 0 || st.Entries != 0 ||
			st.SyncFills != 0 || st.AsyncFills != 0 || st.Bypasses != 2 {
			t.Errorf("stats = %+v, want never rule bypasses with no gate/fill work", st)
		}
		if opens := f.src.opens.Load(); opens != 2 {
			t.Errorf("origin opens = %d, want 2 (one stream per never request)", opens)
		}
	})

	t.Run("oversized untouched", func(t *testing.T) {
		f := newAdminFixture(t, `
cache:
  max_size: 1MiB
  max_entry_size: 1KiB
  min_accesses: 2
  access_window: 1h
`)
		for i := 0; i < 2; i++ {
			resp, body := mainGet(t, f, "/big.bin")
			if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
				t.Fatalf("GET %d Cached-Status = %q, want BYPASS", i+1, got)
			}
			if len(body) != bigSize {
				t.Fatalf("GET %d body len = %d, want %d", i+1, len(body), bigSize)
			}
		}
		st := f.cache.Stats()
		if st.AdmissionGated != 0 || st.Entries != 0 || st.SyncFills != 0 ||
			st.AsyncFills != 0 || st.Bypasses != 2 {
			t.Errorf("stats = %+v, want cutoff bypasses without gate/fill work", st)
		}
	})

	t.Run("cache always bypasses gate", func(t *testing.T) {
		f := newAdminFixture(t, `
cache:
  max_size: 1MiB
  max_entry_size: 1MiB
  min_accesses: 2
  access_window: 1h
rules:
  - match: { path_suffix: .txt }
    cache: always
`)
		resp, _ := mainGet(t, f, "/file.txt")
		if got := resp.Header.Get("Cached-Status"); got != "MISS" {
			t.Fatalf("first GET Cached-Status = %q, want MISS (always overrides gate)", got)
		}
		st := f.cache.Stats()
		if st.RuleForcedAdmissions != 1 || st.AdmissionGated != 0 || st.Entries != 1 || st.SyncFills != 1 {
			t.Errorf("stats = %+v, want forced admission on first access", st)
		}
		resp, _ = mainGet(t, f, "/file.txt")
		if got := resp.Header.Get("Cached-Status"); got != "HIT" {
			t.Errorf("second GET Cached-Status = %q, want HIT", got)
		}
	})

	t.Run("cache always still bound by hard cap", func(t *testing.T) {
		f := newAdminFixture(t, `
cache:
  max_size: 1KiB
  max_entry_size: 1MiB
  min_accesses: 2
  access_window: 1h
rules:
  - match: { path_suffix: .txt }
    cache: always
`)
		resp, body := mainGet(t, f, "/file.txt")
		if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
			t.Fatalf("GET Cached-Status = %q, want BYPASS (cap refusal)", got)
		}
		if len(body) != fileSize {
			t.Fatalf("body len = %d, want %d", len(body), fileSize)
		}
		st := f.cache.Stats()
		if st.RuleAlwaysCapRefusals != 1 || st.AdmissionGated != 0 || st.RuleForcedAdmissions != 0 || st.Entries != 0 {
			t.Errorf("stats = %+v, want cap refusal without gate accounting or stored entry", st)
		}
	})
}

func TestMinimumAccessGateDirectoryListings(t *testing.T) {
	t.Run("sequence", func(t *testing.T) {
		f := newAdminFixture(t, `
cache:
  max_size: 1MiB
  max_entry_size: 1MiB
  min_accesses: 2
  access_window: 1h
autoindex:
  mode: html
`)
		var firstBody string
		for i, want := range []string{"BYPASS", "MISS", "HIT"} {
			resp, body := mainGet(t, f, "/sub/")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %d status = %d, want 200", i+1, resp.StatusCode)
			}
			if got := resp.Header.Get("Cached-Status"); got != want {
				t.Fatalf("GET %d Cached-Status = %q, want %q", i+1, got, want)
			}
			if !strings.Contains(body, "nested.txt") {
				t.Fatalf("GET %d body lacks directory entry: %q", i+1, body)
			}
			if i == 0 {
				firstBody = body
			} else if body != firstBody {
				t.Errorf("GET %d listing bytes differ from first render", i+1)
			}
		}
		st := f.cache.Stats()
		if st.AdmissionGated != 1 || st.Bypasses != 1 || st.Misses != 1 || st.Hits != 1 ||
			st.Entries != 1 || st.SyncFills != 1 {
			t.Errorf("stats = %+v, want gated bypass then fill then hit", st)
		}
	})

	t.Run("cache always overrides gate", func(t *testing.T) {
		f := newAdminFixture(t, `
cache:
  max_size: 1MiB
  max_entry_size: 1MiB
  min_accesses: 2
  access_window: 1h
autoindex:
  mode: html
rules:
  - match: { path_exact: /sub/, path_type: dir }
    cache: always
`)
		resp, _ := mainGet(t, f, "/sub/")
		if got := resp.Header.Get("Cached-Status"); got != "MISS" {
			t.Fatalf("GET Cached-Status = %q, want MISS (always overrides gate)", got)
		}
		st := f.cache.Stats()
		if st.AdmissionGated != 0 || st.RuleForcedAdmissions != 1 || st.Entries != 1 || st.SyncFills != 1 {
			t.Errorf("stats = %+v, want forced listing admission", st)
		}
	})

	t.Run("cache never untouched", func(t *testing.T) {
		f := newAdminFixture(t, `
cache:
  max_size: 1MiB
  max_entry_size: 1MiB
  min_accesses: 2
  access_window: 1h
autoindex:
  mode: html
rules:
  - match: { path_exact: /sub/, path_type: dir }
    cache: never
`)
		for i := 0; i < 2; i++ {
			resp, _ := mainGet(t, f, "/sub/")
			if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
				t.Fatalf("GET %d Cached-Status = %q, want BYPASS", i+1, got)
			}
		}
		st := f.cache.Stats()
		if st.RuleNeverBypasses != 2 || st.AdmissionGated != 0 || st.Entries != 0 || st.SyncFills != 0 {
			t.Errorf("stats = %+v, want never bypasses with no gate/fill work", st)
		}
	})
}

func TestMinimumAccessGateStaleRefillAndAdminRefreshBypass(t *testing.T) {
	clock := newGateClock(time.Unix(1_700_000_000, 0))
	f := newAdminFixtureWithClock(t, `
cache:
  max_size: 1MiB
  max_entry_size: 1MiB
  min_accesses: 2
  access_window: 1h
`, clock.Now)

	writeOrigin := func(content string, mtime time.Time) {
		t.Helper()
		path := filepath.Join(f.cfg.Server.Root, "file.txt")
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}

	resp, _ := mainGet(t, f, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("GET 1 Cached-Status = %q, want BYPASS", got)
	}
	resp, _ = mainGet(t, f, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("GET 2 Cached-Status = %q, want MISS", got)
	}

	// Rotate to a fresh window where the path is below threshold, then
	// change the origin. The stale refill is not a new miss admission:
	// it serves STALE fresh bytes instead of being gated to BYPASS.
	clock.Advance(time.Hour)
	writeOrigin(strings.Repeat("a", 500), time.Unix(1_800_000_000, 0))
	resp, body := mainGet(t, f, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "STALE" {
		t.Fatalf("stale GET Cached-Status = %q, want STALE", got)
	}
	if len(body) != 500 {
		t.Fatalf("stale GET body len = %d, want 500", len(body))
	}
	st := f.cache.Stats()
	if st.Stales != 1 || st.AdmissionGated != 1 || st.Entries != 1 {
		t.Errorf("after stale: stales %d gated %d entries %d, want 1/1/1",
			st.Stales, st.AdmissionGated, st.Entries)
	}

	// Rotate again, change the origin, and invoke admin refresh while
	// the gate is closed for the fresh window: refresh explicitly
	// overrides the gate and refills synchronously.
	clock.Advance(time.Hour)
	writeOrigin(strings.Repeat("b", 400), time.Unix(1_800_000_001, 0))
	resp, body = adminPost(t, f.admin.URL+"/api/refresh?path=file.txt")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/refresh status = %d, want 200 (body %s)", resp.StatusCode, body)
	}
	var refreshed struct {
		Status string `json:"status"`
	}
	decodeJSON(t, "/api/refresh", body, &refreshed)
	if refreshed.Status != "refreshed" {
		t.Fatalf("refresh status = %q, want refreshed", refreshed.Status)
	}
	st = f.cache.Stats()
	if st.AdmissionGated != 1 || st.Entries != 1 {
		t.Errorf("after refresh: gated %d entries %d, want 1/1", st.AdmissionGated, st.Entries)
	}

	// A cached path still HITs even when the current window count alone
	// would be below the gate threshold.
	resp, body = mainGet(t, f, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("post-refresh GET Cached-Status = %q, want HIT", got)
	}
	if len(body) != 400 {
		t.Fatalf("post-refresh GET body len = %d, want 400", len(body))
	}
}

func TestAdmissionGateAdminVisibility(t *testing.T) {
	f := newAdminFixture(t, `
cache:
  max_size: 1MiB
  min_accesses: 2
  access_window: 5m
`)
	// /api/config shows both effective gate knobs.
	resp, body := adminGet(t, f.admin.URL+"/api/config")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/config status = %d, want 200", resp.StatusCode)
	}
	var dump struct {
		Cache struct {
			MinAccesses  int    `json:"min_accesses"`
			AccessWindow string `json:"access_window"`
		} `json:"cache"`
	}
	decodeJSON(t, "/api/config", body, &dump)
	if dump.Cache.MinAccesses != 2 {
		t.Errorf("cache.min_accesses = %d, want 2", dump.Cache.MinAccesses)
	}
	if dump.Cache.AccessWindow != "5m0s" {
		t.Errorf("cache.access_window = %q, want 5m0s", dump.Cache.AccessWindow)
	}

	// The metric exists at zero before any gated request.
	resp, body = adminGet(t, f.admin.URL+"/metrics")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", resp.StatusCode)
	}
	metrics := parseExposition(t, body)
	if got, ok := metrics["cached_admission_gated_total"]; !ok || got != 0 {
		t.Errorf("cached_admission_gated_total = %v (present %t), want 0", got, ok)
	}

	// One gated request is visible in /api/stats and /metrics and is
	// accounted as a normal BYPASS.
	respMain, _ := mainGet(t, f, "/file.txt")
	if got := respMain.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("GET Cached-Status = %q, want BYPASS", got)
	}
	resp, body = adminGet(t, f.admin.URL+"/api/stats")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/stats status = %d, want 200", resp.StatusCode)
	}
	var stats struct {
		Bypasses       int64 `json:"bypasses"`
		AdmissionGated int64 `json:"admission_gated"`
	}
	decodeJSON(t, "/api/stats", body, &stats)
	if stats.AdmissionGated != 1 || stats.Bypasses != 1 {
		t.Errorf("/api/stats = admission_gated %d bypasses %d, want 1/1", stats.AdmissionGated, stats.Bypasses)
	}
	resp, body = adminGet(t, f.admin.URL+"/metrics")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", resp.StatusCode)
	}
	metrics = parseExposition(t, body)
	if got := metrics["cached_admission_gated_total"]; got != 1 {
		t.Errorf("cached_admission_gated_total = %v, want 1", got)
	}
	if got := metrics[`cached_responses_total{decision="bypass"}`]; got != 1 {
		t.Errorf("bypass response counter = %v, want 1", got)
	}

	// A default fixture reports the disabled default and default window.
	def := newAdminFixture(t, "")
	resp, body = adminGet(t, def.admin.URL+"/api/config")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("default /api/config status = %d, want 200", resp.StatusCode)
	}
	decodeJSON(t, "/api/config", body, &dump)
	if dump.Cache.MinAccesses != 0 || dump.Cache.AccessWindow != "5m0s" {
		t.Errorf("default gate config = min_accesses %d access_window %q, want 0 / 5m0s",
			dump.Cache.MinAccesses, dump.Cache.AccessWindow)
	}
}
