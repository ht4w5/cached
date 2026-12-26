package httpapi

import (
	"testing"

	"github.com/ht4w5/cached/internal/domain"
)

type prefillStats struct {
	Active     bool  `json:"active"`
	Total      int64 `json:"total"`
	Remaining  int64 `json:"remaining"`
	Loaded     int64 `json:"loaded"`
	Bytes      int64 `json:"bytes"`
	Skipped    int64 `json:"skipped"`
	Failed     int64 `json:"failed"`
	SaveErrors int64 `json:"save_errors"`
}

type prefillStatsResponse struct {
	Hits     int64 `json:"hits"`
	Misses   int64 `json:"misses"`
	Bypasses int64 `json:"bypasses"`
	Stales   int64 `json:"stales"`
	Fills    struct {
		Sync  int64 `json:"sync"`
		Async int64 `json:"async"`
	} `json:"fills"`
	Prefill prefillStats `json:"prefill"`
}

func readPrefillStats(t *testing.T, f *adminFixture) prefillStatsResponse {
	t.Helper()
	resp, body := adminGet(t, f.admin.URL+"/api/stats")
	if resp.StatusCode != 200 {
		t.Fatalf("/api/stats status = %d, want 200", resp.StatusCode)
	}
	var out prefillStatsResponse
	decodeJSON(t, "/api/stats", body, &out)
	return out
}

func readPrefillMetrics(t *testing.T, f *adminFixture) map[string]float64 {
	t.Helper()
	resp, body := adminGet(t, f.admin.URL+"/metrics")
	if resp.StatusCode != 200 {
		t.Fatalf("/metrics status = %d, want 200", resp.StatusCode)
	}
	return parseExposition(t, body)
}

func checkPrefillMetrics(t *testing.T, m map[string]float64, want struct {
	active, keys, remaining, loaded, bytes, skipped, failed, saveErrors float64
}) {
	t.Helper()
	for name, v := range map[string]float64{
		"cached_prefill_active":               want.active,
		"cached_prefill_keys":                 want.keys,
		"cached_prefill_remaining":            want.remaining,
		"cached_prefill_loaded_total":         want.loaded,
		"cached_prefill_bytes_total":          want.bytes,
		"cached_prefill_skipped_total":        want.skipped,
		"cached_prefill_failed_total":         want.failed,
		"cached_entry_list_save_errors_total": want.saveErrors,
	} {
		if got, ok := m[name]; !ok || got != v {
			t.Errorf("%s = %v (present %v), want %v", name, got, ok, v)
		}
	}
}

func TestPrefillObservationSurfacesInStatsAndMetrics(t *testing.T) {
	// Disabled/no-prefill runs report zeroed prefill state through both
	// /api/stats and /metrics; recording pass progress updates both from
	// the same cache snapshot, including interrupted (active=false with
	// remaining>0) and save-error counts. Serving counters stay untouched.
	f := newAdminFixture(t, "")
	zero := struct{ active, keys, remaining, loaded, bytes, skipped, failed, saveErrors float64 }{}
	stats := readPrefillStats(t, f)
	if stats.Prefill != (prefillStats{}) {
		t.Fatalf("initial /api/stats prefill = %+v, want zero", stats.Prefill)
	}
	checkPrefillMetrics(t, readPrefillMetrics(t, f), zero)

	// Active pass reaching remaining=0, not yet stopped.
	f.cache.RecordPrefillStart(1)
	f.cache.RecordPrefillResult(domain.PrefillLoadedResult, 100)
	stats = readPrefillStats(t, f)
	if want := (prefillStats{Active: true, Total: 1, Remaining: 0, Loaded: 1, Bytes: 100}); stats.Prefill != want {
		t.Errorf("active /api/stats prefill = %+v, want %+v", stats.Prefill, want)
	}
	checkPrefillMetrics(t, readPrefillMetrics(t, f),
		struct{ active, keys, remaining, loaded, bytes, skipped, failed, saveErrors float64 }{1, 1, 0, 1, 100, 0, 0, 0})
	f.cache.RecordPrefillStop()
	if got := readPrefillStats(t, f).Prefill; got != (prefillStats{Total: 1, Loaded: 1, Bytes: 100}) {
		t.Errorf("stopped /api/stats prefill = %+v, want active=false total=1 loaded=1 bytes=100", got)
	}

	// Interrupted second pass: three of four keys processed, one left,
	// plus a skipped key, a failed key, and a save error.
	f.cache.RecordPrefillStart(4)
	f.cache.RecordPrefillResult(domain.PrefillLoadedResult, 25)
	f.cache.RecordPrefillResult(domain.PrefillSkippedResult, 0)
	f.cache.RecordPrefillResult(domain.PrefillFailedResult, 0)
	f.cache.RecordEntryListSaveError()
	stats = readPrefillStats(t, f)
	wantActive := prefillStats{
		Active: true, Total: 4, Remaining: 1,
		Loaded: 2, Bytes: 125, Skipped: 1, Failed: 1, SaveErrors: 1,
	}
	if stats.Prefill != wantActive {
		t.Errorf("second active /api/stats prefill = %+v, want %+v", stats.Prefill, wantActive)
	}
	checkPrefillMetrics(t, readPrefillMetrics(t, f),
		struct{ active, keys, remaining, loaded, bytes, skipped, failed, saveErrors float64 }{1, 4, 1, 2, 125, 1, 1, 1})

	f.cache.RecordPrefillStop()
	stats = readPrefillStats(t, f)
	wantStopped := wantActive
	wantStopped.Active = false
	if stats.Prefill != wantStopped {
		t.Errorf("interrupted /api/stats prefill = %+v, want %+v", stats.Prefill, wantStopped)
	}
	checkPrefillMetrics(t, readPrefillMetrics(t, f),
		struct{ active, keys, remaining, loaded, bytes, skipped, failed, saveErrors float64 }{0, 4, 1, 2, 125, 1, 1, 1})

	// Prefill observation never moved serving/fill counters.
	if stats.Hits != 0 || stats.Misses != 0 || stats.Bypasses != 0 || stats.Stales != 0 ||
		stats.Fills.Sync != 0 || stats.Fills.Async != 0 {
		t.Errorf("prefill moved serving counters: %+v", stats)
	}
}
