package httpapi

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/infra/ratelimit"
)

func diskReadStats(t *testing.T, f *adminFixture) ratelimit.Stats {
	t.Helper()
	resp, body := adminGet(t, f.admin.URL+"/api/stats")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/stats status = %d, want 200", resp.StatusCode)
	}
	var got struct {
		DiskRead ratelimit.Stats `json:"disk_read"`
	}
	decodeJSON(t, "/api/stats", body, &got)
	return got.DiskRead
}

func TestDiskReadRateLimitObservationDisabled(t *testing.T) {
	f := newAdminFixture(t, "")
	if f.limiter != nil {
		t.Fatal("default config must leave the disk read limiter disabled (nil)")
	}

	// Even with real traffic, a disabled limiter reports zeros.
	resp, err := http.Get(f.main.URL + "/file.txt")
	if err != nil {
		t.Fatalf("GET /file.txt: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if got := diskReadStats(t, f); got != (ratelimit.Stats{}) {
		t.Errorf("/api/stats disk_read = %+v, want zeros when disabled", got)
	}

	_, body := adminGet(t, f.admin.URL+"/metrics")
	m := parseExposition(t, body)
	for _, name := range []string{
		"cached_disk_read_limit_bytes_per_sec",
		"cached_disk_read_bytes_total",
		"cached_disk_read_throttled_reads_total",
		"cached_disk_read_wait_seconds_total",
		"cached_disk_read_waiting",
	} {
		if got, ok := m[name]; !ok || got != 0 {
			t.Errorf("%s = %v (present %v), want 0 present", name, got, ok)
		}
	}
}

func TestDiskReadRateLimitObservationActive(t *testing.T) {
	const rate = 1 << 20 // 1MiB/s
	f := newAdminFixture(t, "cache:\n  max_disk_read_bytes_per_sec: 1MiB\n")
	if f.limiter == nil {
		t.Fatal("configured limit must construct a limiter")
	}

	// First reservation is immediate and moves bytes_total without throttling.
	if err := f.limiter.Wait(context.Background(), rate); err != nil {
		t.Fatalf("immediate Wait: %v", err)
	}
	got := diskReadStats(t, f)
	if got.LimitBytesPerSec != rate || got.BytesTotal != rate || got.ThrottledReads != 0 || got.Waiting != 0 {
		t.Fatalf("after first reservation /api/stats disk_read = %+v", got)
	}

	// A second reservation blocks on the reserved second: both surfaces show
	// the waiting reader and the throttled read.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.limiter.Wait(ctx, 64<<10) }()

	pollUntil(t, 2*time.Second, "disk read waiting gauge", func() bool {
		s := diskReadStats(t, f)
		return s.Waiting == 1 && s.ThrottledReads == 1
	})
	time.Sleep(20 * time.Millisecond) // ensure measurable wait time accrues

	_, body := adminGet(t, f.admin.URL+"/metrics")
	m := parseExposition(t, body)
	for name, want := range map[string]float64{
		"cached_disk_read_limit_bytes_per_sec":   rate,
		"cached_disk_read_bytes_total":           rate, // canceled reservation not admitted
		"cached_disk_read_throttled_reads_total": 1,
		"cached_disk_read_waiting":               1,
	} {
		if got, ok := m[name]; !ok || got != want {
			t.Errorf("%s = %v (present %v), want %v", name, got, ok, want)
		}
	}
	if _, ok := m["cached_disk_read_wait_seconds_total"]; !ok {
		t.Error("cached_disk_read_wait_seconds_total missing from exposition")
	}

	cancel()
	if err := <-done; err == nil {
		t.Fatalf("canceled Wait returned nil, want context error")
	}
	s := diskReadStats(t, f)
	if s.Waiting != 0 {
		t.Errorf("Waiting after cancel = %d, want 0", s.Waiting)
	}
	if s.BytesTotal != rate {
		t.Errorf("BytesTotal after canceled wait = %d, want %d", s.BytesTotal, rate)
	}
	if s.WaitSecondsTotal <= 0 {
		t.Errorf("WaitSecondsTotal after blocked wait = %v, want > 0", s.WaitSecondsTotal)
	}
	_, body = adminGet(t, f.admin.URL+"/metrics")
	waitSecs, err := metricByName(body, "cached_disk_read_wait_seconds_total")
	if err != nil {
		t.Fatalf("wait seconds metric: %v", err)
	}
	if waitSecs <= 0 {
		t.Errorf("cached_disk_read_wait_seconds_total = %v, want > 0 after blocked wait", waitSecs)
	}
}

// metricByName extracts one unlabeled series value from a raw exposition body.
func metricByName(body, name string) (float64, error) {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		gotName, value, ok := strings.Cut(line, " ")
		if ok && gotName == name {
			return strconv.ParseFloat(value, 64)
		}
	}
	return 0, io.EOF
}

func TestDiskReadRateLimitPacesServingReadPaths(t *testing.T) {
	const rate = 4 << 20 // 4MiB/s; 256KiB big.bin takes ~60ms across chunks
	for _, tt := range []struct {
		name       string
		yaml       string
		wantStatus string
	}{
		{
			name:       "sync fill",
			yaml:       "cache:\n  max_disk_read_bytes_per_sec: 4MiB\n",
			wantStatus: "MISS",
		},
		{
			name:       "bypass stream",
			yaml:       "cache:\n  max_disk_read_bytes_per_sec: 4MiB\nrules:\n  - match: { path_suffix: .bin }\n    cache: never\n",
			wantStatus: "BYPASS",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newAdminFixture(t, tt.yaml)
			if f.limiter == nil {
				t.Fatal("configured limit must construct a limiter")
			}
			start := time.Now()
			resp, err := http.Get(f.main.URL + "/big.bin")
			if err != nil {
				t.Fatalf("GET /big.bin: %v", err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			elapsed := time.Since(start)
			if resp.StatusCode != http.StatusOK || len(body) != bigSize {
				t.Fatalf("response = %d len %d, want 200 len %d", resp.StatusCode, len(body), bigSize)
			}
			if got := resp.Header.Get("Cached-Status"); got != tt.wantStatus {
				t.Errorf("Cached-Status = %q, want %q", got, tt.wantStatus)
			}
			if elapsed < 30*time.Millisecond {
				t.Errorf("elapsed = %v, want >= 30ms paced at 4MiB/s for 256KiB", elapsed)
			}
			st := f.limiter.Stats()
			if st.LimitBytesPerSec != rate || st.BytesTotal < bigSize || st.ThrottledReads == 0 {
				t.Errorf("limiter stats = %+v, want limit=%d bytes>=%d throttled>0", st, rate, bigSize)
			}
		})
	}
}

func TestDiskReadRateLimitPacesAsyncLoader(t *testing.T) {
	const rate = 4 << 20
	f := newAdminFixture(t, "cache:\n  max_disk_read_bytes_per_sec: 4MiB\n  sync_fill_max: 1KiB\n")
	if f.limiter == nil {
		t.Fatal("configured limit must construct a limiter")
	}

	// A tiny Range request streams only 1 byte (BYPASS) while the async
	// loader reads the full 256KiB in the background under the shared
	// limit. The cache entry can only appear after that paced loader read.
	start := time.Now()
	req, err := http.NewRequest(http.MethodGet, f.main.URL+"/big.bin", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("range GET /big.bin: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || len(body) != 1 {
		t.Fatalf("range response = %d len %d, want 206 len 1", resp.StatusCode, len(body))
	}
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Errorf("Cached-Status = %q, want BYPASS for an async miss", got)
	}

	pollUntil(t, 2*time.Second, "async loader stored big.bin", func() bool {
		_, ok := f.cache.Lookup("big.bin")
		return ok
	})
	elapsed := time.Since(start)
	if elapsed < 30*time.Millisecond {
		t.Errorf("async loader stored big.bin in %v, want >= 30ms paced at 4MiB/s for 256KiB", elapsed)
	}
	st := f.limiter.Stats()
	if st.LimitBytesPerSec != rate || st.BytesTotal < bigSize || st.ThrottledReads == 0 {
		t.Errorf("limiter stats = %+v, want limit=%d bytes>=%d throttled>0 (loader read full file)", st, rate, bigSize)
	}
}
