// Command replay runs the offline retention-policy simulator over a
// locally extracted mirror-workload dataset (plans/24h-replay-tuning.md
// follow-up #2): it replays a chronological GET stream through an
// in-memory mirror of the W-TinyLFU retention policy (ADR-0001) and the
// reserve-before-read hard cap (ADR-0002), printing one RESULT row per
// configuration with request/byte hit rates, fill/evict/reject
// counters, and final per-shard usage/skew.
//
// Datasets are operator-local and never committed to the repository.
// The extraction contract (TSV columns, access-log query filters,
// re-extract triggers) lives in docs/replay.md; this tool only reads
// the two gzipped TSVs from -dir:
//
//	files-24h.tsv.gz	path, repo, size_bytes, requests, bytes_served,
//				unique_clients, hourly_requests (header row)
//	events.tsv.gz		ts_ms, path, body_bytes (header row,
//				chronological)
//
// Each positional config argument is a comma spec:
//
//	capGiB,shards,weight,maxEntryGiB,sketchBits[,windowRatio,
//	protectedRatio,syncFillMiB[,largeShards,largeQuotaGiB
//	[,sizeAdmit[,sketchAgingAdds[,greedyMode]]]]]
//
// with weight one of requests|bytes|hybrid plus the sim-only
// normalization prototypes hybridcapK|invlog|smallbudgetF[:KiB],
// maxEntryGiB >= 1e6 meaning unlimited, and the optional sizeAdmit
// selecting the size-aware admission prototype (sim-only, not the
// production policy): off (default) | hot | thF:T | protF — e.g.
// th0.25:4, prot0.10. hot requires a candidate to beat the max
// estimate over everything it would evict; thF:T adds a minimum
// estimate T for candidates above fraction F of the shard quota;
// protF forbids oversized candidates from displacing protected
// entries. The optional 12th field is sketchAgingAdds (0 = legacy
// width-derived cells/2). Environment: HOURLY=1 prints per-hour buckets
// (hours relative to the first event); DUMP[=HITS] prints the top
// hit-byte (or hit-count) paths.
//
// Flag -sketch-audit replays each config with a parallel legacy
// unmasked sketch and prints one AUDIT line per config: polluted
// even-cell writes / total writes, uint8 wrap count, and estimate
// comparisons (buggy vs masked) with over/under counts and max diff.
//
// Usage: go run ./scripts/replay -dir .dev/replay-24h "40,8,hybrid,4.5,23"
//
// The core (sim.go) is kept behavior-identical to
// internal/infra/memorycache: shared constants are imported and
// parity_test.go fails the build when either side drifts.
package main

import (
	"bufio"
	"compress/gzip"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ht4w5/cached/internal/infra/memorycache"
)

func parseConfig(spec string) (simConfig, error) {
	parts := strings.Split(spec, ",")
	if len(parts) < 5 {
		return simConfig{}, fmt.Errorf("config %q needs capGiB,shards,weight,maxEntryGiB,sketchBits", spec)
	}
	c := simConfig{windowRatio: 0.01, protRatio: 0.80, syncFillMiB: 4, sketchAgingAdds: memorycache.DefaultSketchAgingAdds}
	var err error
	if c.capGiB, err = strconv.ParseFloat(parts[0], 64); err != nil {
		return c, err
	}
	if c.shards, err = strconv.Atoi(parts[1]); err != nil {
		return c, err
	}
	c.weight = parts[2]
	if c.maxEntryGiB, err = strconv.ParseFloat(parts[3], 64); err != nil {
		return c, err
	}
	if c.sketchBits, err = strconv.Atoi(parts[4]); err != nil {
		return c, err
	}
	if len(parts) > 5 {
		if c.windowRatio, err = strconv.ParseFloat(parts[5], 64); err != nil {
			return c, err
		}
	}
	if len(parts) > 6 {
		if c.protRatio, err = strconv.ParseFloat(parts[6], 64); err != nil {
			return c, err
		}
	}
	if len(parts) > 7 {
		if c.syncFillMiB, err = strconv.ParseFloat(parts[7], 64); err != nil {
			return c, err
		}
	}
	if len(parts) > 8 {
		if c.largeShards, err = strconv.Atoi(parts[8]); err != nil {
			return c, err
		}
	}
	if len(parts) > 9 {
		if c.largeQuotaGiB, err = strconv.ParseFloat(parts[9], 64); err != nil {
			return c, err
		}
	}
	if len(parts) > 10 {
		if err := parseSizeMode(parts[10], &c); err != nil {
			return c, err
		}
	}
	if len(parts) > 11 {
		if c.sketchAgingAdds, err = strconv.ParseUint(parts[11], 10, 64); err != nil {
			return c, err
		}
	}
	if len(parts) > 12 {
		mode, err := parseGreedyMode(parts[12])
		if err != nil {
			return c, err
		}
		c.greedyMode = mode
	}
	return prepareWeight(c)
}

// parseGreedyMode is the single parse/validate point for the optional
// 13th config field; empty means the production default.
func parseGreedyMode(s string) (greedyMode, error) {
	switch s {
	case "", string(greedyProduction):
		return greedyProduction, nil
	case string(greedyOff):
		return greedyOff, nil
	case string(greedyVal):
		return greedyVal, nil
	}
	return "", fmt.Errorf("greedy mode %q must be off|greedyval|greedydensity", s)
}

// parseSizeMode parses the optional 11th config field: the size-aware
// admission prototype selector (plans/24h-replay-tuning.md item 3).
// Sim-only — the production policy is always "off".
func parseSizeMode(spec string, c *simConfig) error {
	c.sizeMode = sizeAdmissionOff
	c.sizeSpec = spec
	switch {
	case spec == "" || spec == "off":
		return nil
	case spec == "hot":
		c.sizeMode = sizeAdmissionHot
		return nil
	case strings.HasPrefix(spec, "th"):
		ff := strings.Split(strings.TrimPrefix(spec, "th"), ":")
		if len(ff) != 2 {
			return fmt.Errorf("size-admit %q must be thF:T (e.g. th0.25:4)", spec)
		}
		frac, err := strconv.ParseFloat(ff[0], 64)
		if err != nil || frac <= 0 || frac > 1 {
			return fmt.Errorf("size-admit %q: fraction must be in (0,1]", spec)
		}
		t, err := strconv.Atoi(ff[1])
		if err != nil || t < 1 || t > 15 {
			return fmt.Errorf("size-admit %q: threshold must be 1..15 (sketch estimates saturate at 15)", spec)
		}
		c.sizeMode, c.sizeFrac, c.sizeThresh = sizeAdmissionTh, frac, uint8(t)
		return nil
	case strings.HasPrefix(spec, "prot"):
		frac, err := strconv.ParseFloat(strings.TrimPrefix(spec, "prot"), 64)
		if err != nil || frac <= 0 || frac > 1 {
			return fmt.Errorf("size-admit %q: fraction must be in (0,1] (e.g. prot0.25)", spec)
		}
		c.sizeMode, c.sizeFrac = sizeAdmissionProt, frac
		return nil
	}
	return fmt.Errorf("size-admit %q must be off|hot|thF:T|protF", spec)
}

// datasetFail reports a dataset error and points at the extraction
// contract instead of a bare panic: the datasets are operator-local.
func datasetFail(name string, err error) {
	fmt.Fprintf(os.Stderr, "error: %s: %v\n\n", name, err)
	fmt.Fprintln(os.Stderr, "Datasets are operator-local and never committed; see docs/replay.md for")
	fmt.Fprintf(os.Stderr, "the extraction contract and instructions to produce %s under the -dir directory.\n", name)
	os.Exit(1)
}

func main() {
	dir := flag.String("dir", ".", "directory containing files-24h.tsv.gz and events.tsv.gz")
	pin := flag.String("pin", "", "pipe-separated exact paths treated as cache: always")
	skipPrefix := flag.String("skip-prefix", "", "skip events whose path starts with this prefix")
	sketchAudit := flag.Bool("sketch-audit", false, "replay a parallel legacy unmasked sketch and print per-config AUDIT rows")
	flag.Parse()
	pinSet := map[int32]bool{}
	pinPaths := strings.Split(*pin, "|")
	configs := []simConfig{}
	for _, a := range flag.Args() {
		c, err := parseConfig(a)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		c.auditSketch = *sketchAudit
		configs = append(configs, c)
	}
	if len(configs) == 0 {
		configs = append(configs, simConfig{
			capGiB: 64, shards: 8, weight: "bytes", maxEntryGiB: 6.25,
			sketchBits: 23, sketchAgingAdds: memorycache.DefaultSketchAgingAdds,
			windowRatio: 0.01, protRatio: 0.80, syncFillMiB: 4,
			auditSketch: *sketchAudit,
		})
	}

	// Load file metadata.
	fm := map[string]int32{}
	var files []fileInfo
	f, err := os.Open(filepath.Join(*dir, "files-24h.tsv.gz"))
	if err != nil {
		datasetFail("files-24h.tsv.gz", err)
	}
	gr, err := gzip.NewReader(f)
	if err != nil {
		datasetFail("files-24h.tsv.gz", err)
	}
	br := bufio.NewReaderSize(gr, 1<<20)
	// skip header
	if _, err := br.ReadString('\n'); err != nil {
		datasetFail("files-24h.tsv.gz", err)
	}
	for {
		line, err := br.ReadString('\n')
		if len(line) == 0 && err != nil {
			break
		}
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		fields := strings.Split(line, "\t")
		if len(fields) < 7 {
			fmt.Fprintf(os.Stderr, "bad files line fields=%d: %q\n", len(fields), line[:min(len(line), 100)])
			os.Exit(1)
		}
		path := fields[0]
		size, _ := strconv.ParseInt(fields[2], 10, 64)
		key := strings.TrimPrefix(path, "/")
		id := int32(len(files))
		fm[path] = id
		pathOf = append(pathOf, path)
		files = append(files, fileInfo{
			size:      size,
			accounted: int64(len(key)) + size + entryOverhead,
			h64:       hash64s(key),
			shard32:   hash32(key),
		})
		if err != nil {
			break
		}
	}
	gr.Close()
	f.Close()
	for _, pp := range pinPaths {
		if pp == "" {
			continue
		}
		if id, ok := fm[pp]; ok {
			pinSet[id] = true
		} else {
			fmt.Fprintf(os.Stderr, "pin path not found: %s\n", pp)
		}
	}
	fmt.Fprintf(os.Stderr, "loaded %d files (pinned=%d)\n", len(files), len(pinSet))

	// Load events, translate paths to ids. Hours are bucketed
	// relative to the first kept event: the dataset records a window,
	// not an absolute origin.
	var ids []int32
	var bodies []uint64
	var hours []uint8
	ef, err := os.Open(filepath.Join(*dir, "events.tsv.gz"))
	if err != nil {
		datasetFail("events.tsv.gz", err)
	}
	egr, err := gzip.NewReader(ef)
	if err != nil {
		datasetFail("events.tsv.gz", err)
	}
	ebr := bufio.NewReaderSize(egr, 1<<20)
	if _, err := ebr.ReadString('\n'); err != nil {
		datasetFail("events.tsv.gz", err)
	}
	var totalBytes uint64
	startMs := int64(-1)
	for {
		line, err := ebr.ReadString('\n')
		if len(line) == 0 && err != nil {
			break
		}
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) < 3 {
			fmt.Fprintf(os.Stderr, "bad events line fields=%d: %q\n", len(fields), line[:min(len(line), 100)])
			os.Exit(1)
		}
		ts, _ := strconv.ParseInt(fields[0], 10, 64)
		path := fields[1]
		if *skipPrefix != "" && strings.HasPrefix(path, *skipPrefix) {
			continue
		}
		body, _ := strconv.ParseUint(fields[2], 10, 64)
		id, ok := fm[path]
		if !ok {
			fmt.Fprintf(os.Stderr, "event path missing from files: %q\n", path)
			os.Exit(1)
		}
		if startMs < 0 {
			startMs = ts
		}
		h := (ts - startMs) / 3600000
		if h < 0 {
			h = 0
		}
		if h > 23 {
			h = 23
		}
		ids = append(ids, id)
		bodies = append(bodies, body)
		hours = append(hours, uint8(h))
		totalBytes += body
		if err != nil {
			break
		}
	}
	egr.Close()
	ef.Close()
	fm = nil
	fmt.Fprintf(os.Stderr, "loaded %d events, %.2f GiB body bytes\n", len(ids), float64(totalBytes)/(1<<30))

	nFiles := len(files)
	for _, cfg := range configs {
		res := run(cfg, files, ids, bodies, hours, nFiles, pinSet)
		printResult(cfg, res)
	}
}

func printResult(cfg simConfig, r result) {
	hitPct := 100 * float64(r.hits) / float64(r.requests)
	byteHit := 0.0
	if r.bodyBytes > 0 {
		byteHit = 100 * float64(r.hitBytes) / float64(r.bodyBytes)
	}
	ramPct := 0.0
	if r.bodyBytes > 0 {
		ramPct = 100 * float64(r.ramBytes) / float64(r.bodyBytes)
	}
	fmt.Printf("RESULT\t%s\trequests=%d\thits=%d\thit=%.2f%%\tsyncMiss=%d\tbypass=%d\tasync=%d\tfills=%d\trej=%d\tcapFail=%d\tevict=%d\thitBytes=%.2f%%\tramBytes=%.2f%%\tfillTB=%.3f\tfinalEntries=%d\tfinalGB=%.2f\tmaxShardGB=%.2f\n",
		r.cfgName, r.requests, r.hits, hitPct, r.syncMiss, r.bypass, r.asyncReq, r.fillsStored, r.fillsReject, r.fillsCapFail, r.evictions,
		byteHit, ramPct, float64(r.fillBytes)/(1<<40), r.finalEntries, float64(r.finalAccounted)/(1<<30), float64(r.maxShardAccounted)/(1<<30))
	if os.Getenv("HOURLY") != "" {
		for h := 0; h < 24; h++ {
			if r.hourReq[h] == 0 {
				continue
			}
			fmt.Printf("HOUR\t%02d\treq=%d\thit=%.2f%%\tbody=%.2fGB\thitBytes=%.2f%%\n", h, r.hourReq[h], 100*float64(r.hourHit[h])/float64(r.hourReq[h]), float64(r.hourBody[h])/(1<<30), 100*float64(r.hourHitBytes[h])/float64(maxu(r.hourBody[h], 1)))
		}
	}
	if a := r.sketchAudit; a != nil {
		pollutedPct, diffPct := 0.0, 0.0
		if a.writes > 0 {
			pollutedPct = 100 * float64(a.polluted) / float64(a.writes)
		}
		if a.checks > 0 {
			diffPct = 100 * float64(a.diffs) / float64(a.checks)
		}
		fmt.Printf("AUDIT\t%s\twrites=%d\teven=%d\tpolluted=%d\tpollutedPct=%.4f%%\twraps=%d\testChecks=%d\testDiffs=%d\testDiffPct=%.4f%%\tover=%d\tunder=%d\tmaxDiff=%d\n",
			r.cfgName, a.writes, a.evenWrites, a.polluted, pollutedPct, a.wraps,
			a.checks, a.diffs, diffPct, a.over, a.under, a.maxDiff)
	}
}

func maxu(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}
