// The synthetic parity test (plans/24h-replay-tuning.md item 2): the
// replay simulator must decide exactly what the real
// internal/infra/memorycache decides, event for event. A deterministic
// seeded workload — hot metadata with Zipf-style reuse, a two-request
// tail, one-hit junk, large multi-victim candidates, over-max_entry
// streams, a `cache: always` pin, and a pin the hard cap must refuse —
// runs through both engines, and the live cache is the oracle: per-event
// decision classes, the final resident key set with its retention
// segments, per-shard accounted bytes, and total evictions must match.
//
// When a deliberate policy change breaks parity, this test is what says
// "update the simulator (and re-run the site profiles)" — drift in
// either direction is caught, because neither side is a frozen golden.
package main

import (
	"errors"
	"fmt"
	"io"
	mrand "math/rand"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

// synthFile is one workload object. size is the origin size; accounted
// bytes are computed exactly as both engines do (key + size + the
// domain's fixed entry overhead).
type synthFile struct {
	key    string
	size   int64
	pinned bool
}

func (f *synthFile) accounted() int64 {
	return int64(len(f.key)) + f.size + entryOverhead
}

// fakeOrigin is a domain.File whose Stat reports the scripted size and
// whose reads return exactly that many bytes then EOF — the grew probe
// after a fill finds nothing, so every fill commits.
type fakeOrigin struct {
	size   int64
	offset int64
}

func (f *fakeOrigin) Stat() (domain.FileStat, error) {
	return domain.FileStat{Size: f.size, ModTime: time.Unix(1700000000, 0)}, nil
}

func (f *fakeOrigin) Read(p []byte) (int, error) {
	if f.offset >= f.size {
		return 0, io.EOF
	}
	n := int64(len(p))
	if f.size-f.offset < n {
		n = f.size - f.offset
	}
	f.offset += n
	return int(n), nil
}

func (f *fakeOrigin) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		f.offset = offset
	case io.SeekCurrent:
		f.offset += offset
	case io.SeekEnd:
		f.offset = f.size + offset
	}
	return f.offset, nil
}

func (f *fakeOrigin) Close() error { return nil }

// buildWorkload returns the file set and the chronological access
// stream (file indexes). One fixed seed; no environment input, so the
// replay is byte-for-byte repeatable.
func buildWorkload() (files []synthFile, events []int32) {
	rng := mrand.New(mrand.NewSource(42))
	add := func(key string, size int64, pinned bool) int32 {
		files = append(files, synthFile{key: key, size: size, pinned: pinned})
		return int32(len(files) - 1)
	}

	// Hot metadata: 24 small files the storm phase reuses in tiers.
	var hot []int32
	for i := 0; i < 24; i++ {
		hot = append(hot, add(fmt.Sprintf("hot/metadata-%02d.json", i), int64(2048+rng.Intn(6144)), false))
	}
	// Two-request tail: one warm-up request each; the second requests
	// arrive during and after the storm (the update/scan shape).
	var tail []int32
	for i := 0; i < 140; i++ {
		tail = append(tail, add(fmt.Sprintf("pool/package-%03d.deb", i), int64(16*1024+rng.Intn(48*1024)), false))
	}
	// One-hit junk: the never-reused tail.
	var junk []int32
	for i := 0; i < 60; i++ {
		junk = append(junk, add(fmt.Sprintf("junk/tmp-%02d.bin", i), int64(4*1024+rng.Intn(28*1024)), false))
	}
	// Large candidates: a few hundred-KiB objects whose fills evict many
	// small entries each — the multi-victim admission path.
	var large []int32
	for i := 0; i < 6; i++ {
		large = append(large, add(fmt.Sprintf("iso/dvd-%d.iso", i), int64(300*1024+rng.Intn(100*1024)), false))
	}
	// Over-max_entry streams: never considered for storage.
	var huge []int32
	for i := 0; i < 2; i++ {
		huge = append(huge, add(fmt.Sprintf("iso/huge-%d.iso", i), 600*1024, false))
	}
	// Pins: one hot pinned path (FillAlways stores it), and one pinned
	// path the shard quota must refuse (ErrCapRefused).
	pinHot := add("pin/release.json", 100*1024, true)
	pinRefused := add("pin/too-big.img", 600*1024, true)

	// Warm-up: junk and the tail's first requests fill the shards and
	// put every candidate under eviction pressure.
	for _, id := range junk {
		events = append(events, id)
	}
	for _, id := range tail {
		events = append(events, id)
	}
	// Storm: 1500 draws over the hot tiers, the large objects, the
	// over-max streams, the pins, and occasional tail re-accesses.
	for i := 0; i < 1500; i++ {
		r := rng.Intn(100)
		switch {
		case r < 55:
			events = append(events, hot[rng.Intn(6)])
		case r < 80:
			events = append(events, hot[6+rng.Intn(18)])
		case r < 90:
			events = append(events, large[rng.Intn(len(large))])
		case r < 94:
			events = append(events, huge[rng.Intn(len(huge))])
		case r < 96:
			events = append(events, pinHot)
		case r < 97:
			events = append(events, pinRefused)
		default:
			events = append(events, tail[rng.Intn(len(tail))])
		}
	}
	// Large bursts at full pressure: each stored fill is a multi-victim
	// decision; each rejected one proves the guard bites.
	for round := 0; round < 3; round++ {
		for _, id := range large {
			events = append(events, id)
		}
	}
	// The tail's second requests, then a final pass over the hot set so
	// promotions and aging have all fired by the end.
	for _, id := range tail {
		events = append(events, id)
	}
	for _, id := range hot {
		events = append(events, id)
	}
	events = append(events, pinHot, pinHot)
	return files, events
}

// driveSim replays the stream through the simulator core with tracing
// enabled and returns the sim's per-event classes, final residency
// (id -> segment), per-shard accounted bytes, and the full result
// counters.
func driveSim(cfg simConfig, files []synthFile, events []int32) (classes []uint8, resident map[int32]uint8, shardHeld []int64, res result) {
	fis := make([]fileInfo, len(files))
	pinSet := map[int32]bool{}
	for i, f := range files {
		fis[i] = fileInfo{
			size:      f.size,
			accounted: f.accounted(),
			h64:       hash64s(f.key),
			shard32:   hash32(f.key),
		}
		if f.pinned {
			pinSet[int32(i)] = true
		}
	}
	bodies := make([]uint64, len(events))
	hours := make([]uint8, len(events))
	tracing = &replayTrace{}
	defer func() { tracing = nil }()
	res = run(cfg, fis, events, bodies, hours, len(fis), pinSet)
	classes = tracing.classes
	resident = make(map[int32]uint8, len(tracing.resident))
	for i, id := range tracing.resident {
		resident[id] = tracing.segs[i]
	}
	return classes, resident, tracing.shardHeld, res
}

// driveMemorycache replays the same stream through the real cache and
// returns the same views. The harness mirrors the app's flow around the
// cache seam: Lookup on every request, the max_entry gate before Fill
// (the rule layer's job in the real system), Fill for candidates, and
// FillAlways for pinned paths.
func driveMemorycache(t *testing.T, cfg simConfig, capBytes, maxEntry int64, files []synthFile, events []int32) (classes []uint8, resident map[string]string, shardHeld []int64, evictions int64) {
	t.Helper()
	c, err := memorycache.New(memorycache.Options{
		Cap:             capBytes,
		Shards:          cfg.shards,
		WindowRatio:     cfg.windowRatio,
		ProtectedRatio:  cfg.protRatio,
		SketchWidthBits: cfg.sketchBits,
		SketchAgingAdds: cfg.sketchAgingAdds,
		AdmissionWeight: domain.WeightHybrid,
	})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	for _, id := range events {
		f := &files[id]
		if _, ok := c.Lookup(f.key); ok {
			classes = append(classes, tcHit)
			continue
		}
		if !f.pinned && f.size > maxEntry {
			classes = append(classes, tcBypass)
			continue
		}
		if f.pinned {
			_, stored, err := c.FillAlways(f.key, &fakeOrigin{size: f.size})
			switch {
			case err != nil:
				if !errors.Is(err, domain.ErrCapRefused) {
					t.Fatalf("FillAlways %s: %v", f.key, err)
				}
				classes = append(classes, tcCapFail)
			case stored:
				classes = append(classes, tcStored)
			default:
				t.Fatalf("FillAlways %s: neither stored nor refused", f.key)
			}
			continue
		}
		if _, stored, err := c.Fill(f.key, &fakeOrigin{size: f.size}); err != nil {
			t.Fatalf("Fill %s: %v", f.key, err)
		} else if stored {
			classes = append(classes, tcStored)
		} else {
			classes = append(classes, tcNotStored)
		}
	}
	resident = map[string]string{}
	for _, d := range c.Entries() {
		resident[d.Key] = string(d.Segment)
	}
	for _, u := range c.Usage() {
		shardHeld = append(shardHeld, u.Accounted)
	}
	return classes, resident, shardHeld, c.Stats().Evictions
}

func className(c uint8) string {
	switch c {
	case tcBypass:
		return "bypass"
	case tcHit:
		return "hit"
	case tcStored:
		return "stored"
	case tcNotStored:
		return "not-stored"
	case tcCapFail:
		return "cap-refused"
	}
	return "?"
}

// segmentName maps the sim's segment number onto the domain's segment
// strings, the real cache's own vocabulary for where retention holds an
// entry.
func segmentName(seg uint8) string {
	switch seg {
	case 0:
		return string(domain.SegmentWindow)
	case 1:
		return string(domain.SegmentProbation)
	case 2:
		return string(domain.SegmentProtected)
	}
	return "?"
}

func TestParityWithMemorycache(t *testing.T) {
	for _, aging := range []uint64{0, 200} {
		t.Run(fmt.Sprintf("aging=%d", aging), func(t *testing.T) {
			testParityWithMemorycache(t, aging)
		})
	}
}

func testParityWithMemorycache(t *testing.T, sketchAgingAdds uint64) {
	// Small quotas and a narrow sketch keep every policy path active on
	// a workload of a few thousand events: spills and demotions run
	// constantly, admission compares reject, large fills evict many
	// victims at once, and the sketch halves (ages) several times.
	cfg := simConfig{
		capGiB:          0.002, // ~2MiB cap; ~524KiB per shard
		shards:          4,
		weight:          "hybrid",
		sketchBits:      8, // per-shard width 6: aging fires repeatedly
		sketchAgingAdds: sketchAgingAdds,
		windowRatio:     0.01,
		protRatio:       0.80,
		syncFillMiB:     4,
	}
	// The sim computes its byte figures from the GiB float; derive the
	// real cache's inputs with the identical expressions so both sides
	// see the same cap, per-shard quota, and max_entry cutoff.
	capBytes := int64(cfg.capGiB * float64(1<<30))
	quota := capBytes / int64(cfg.shards)
	cfg.maxEntryGiB = float64(quota) / float64(1<<30)
	maxEntry := int64(cfg.maxEntryGiB * float64(1<<30))
	if maxEntry != quota {
		t.Fatalf("max_entry round trip drifted: %d != quota %d", maxEntry, quota)
	}

	files, events := buildWorkload()
	simClasses, simResident, simShardHeld, simRes := driveSim(cfg, files, events)
	realClasses, realResident, realShardHeld, realEvict := driveMemorycache(t, cfg, capBytes, maxEntry, files, events)

	// Per-event decision classes, in order.
	if len(simClasses) != len(realClasses) {
		t.Fatalf("class stream lengths differ: sim %d, real %d", len(simClasses), len(realClasses))
	}
	classCount := [5]int{}
	for i := range realClasses {
		classCount[realClasses[i]]++
		if simClasses[i] != realClasses[i] {
			t.Fatalf("event %d (%s): sim says %s, real cache says %s",
				i, files[events[i]].key, className(simClasses[i]), className(realClasses[i]))
		}
	}

	// Workload coverage: every decision path must have fired, or the
	// parity above is vacuous for that path.
	for _, want := range []struct {
		class uint8
		min   int
	}{
		{tcHit, 200},
		{tcStored, 30},
		{tcNotStored, 30},
		{tcBypass, 1},
		{tcCapFail, 1},
	} {
		if classCount[want.class] < want.min {
			t.Errorf("workload too weak: only %d %s decisions (want >= %d)",
				classCount[want.class], className(want.class), want.min)
		}
	}
	if simEvict := simRes.evictions; simEvict < 50 {
		t.Errorf("workload too weak: only %d evictions (want >= 50)", simEvict)
	}

	// Final residency, including which segment holds each entry.
	simKeys := make(map[string]string, len(simResident))
	for id, seg := range simResident {
		simKeys[files[id].key] = segmentName(seg)
	}
	if len(simKeys) != len(realResident) {
		t.Errorf("resident set sizes differ: sim %d, real %d", len(simKeys), len(realResident))
	}
	missingReal, segDiff := 0, 0
	for k, seg := range simKeys {
		realSeg, ok := realResident[k]
		if !ok {
			missingReal++
			if missingReal <= 10 {
				t.Errorf("sim resident but real cache evicted: %s", k)
			}
			continue
		}
		if realSeg != seg {
			segDiff++
			if segDiff <= 10 {
				t.Errorf("%s: sim holds in %s, real cache holds in %s", k, seg, realSeg)
			}
		}
	}
	missingSim := 0
	for k := range realResident {
		if _, ok := simKeys[k]; !ok {
			missingSim++
			if missingSim <= 10 {
				t.Errorf("real cache resident but sim evicted: %s", k)
			}
		}
	}
	// Promotions must have fired: protected holding entries is what
	// makes the segment comparison meaningful.
	protected := 0
	for _, seg := range simKeys {
		if seg == string(domain.SegmentProtected) {
			protected++
		}
	}
	if protected < 5 {
		t.Errorf("workload too weak: only %d protected entries (want >= 5)", protected)
	}

	// Per-shard accounted bytes and total evictions.
	if len(simShardHeld) != len(realShardHeld) {
		t.Fatalf("shard count differs: sim %d, real %d", len(simShardHeld), len(realShardHeld))
	}
	for i := range realShardHeld {
		if simShardHeld[i] != realShardHeld[i] {
			t.Errorf("shard %d accounted: sim %d, real %d", i, simShardHeld[i], realShardHeld[i])
		}
	}
	if simRes.evictions != realEvict {
		t.Errorf("evictions: sim %d, real %d", simRes.evictions, realEvict)
	}
}

// TestSizeAwareModesBite proves the sim-only admission prototypes
// decide what they claim, on a hand-built deterministic scenario:
// ten small entries fill a one-shard cache exactly, three of them get
// touched hot (promoted into protected) while the sketch ages (the
// cold entries halve to zero), then one candidate that fits the quota
// but not the free space must evict everyone — including the protected
// hot entries — to be stored. Production's compare (off) stores it;
// each size-aware guard must refuse it, and a fraction set above the
// candidate's share must leave it stored (the gate, not the guard,
// decides). The off behavior itself is pinned against the real cache
// by TestParityWithMemorycache.
func TestSizeAwareModesBite(t *testing.T) {
	// Small files: 3-char keys + 100B + 256B overhead = 359 accounted;
	// ten of them fill the shard exactly. The large candidate: 3000B,
	// accounted 3259 <= quota 3590, so only the admission decision
	// stands between it and evicting the whole shard.
	const (
		quota = int64(10 * (len("s00") + 100 + 256))
		large = int64(len("big") + 3000 + 256)
	)
	if large > quota {
		t.Fatalf("bad fixture: large accounted %d exceeds quota %d", large, quota)
	}
	base := simConfig{
		capGiB:      float64(quota) / float64(1<<30), // exact: exponent shift only
		shards:      1,
		weight:      "hybrid",
		sketchBits:  6, // width 6: the sketch halves once during the hot phase
		windowRatio: 0.01,
		protRatio:   0.80,
		syncFillMiB: 4,
	}
	base.maxEntryGiB = float64(quota) / float64(1<<30)

	var files []synthFile
	add := func(key string, size int64) int32 {
		files = append(files, synthFile{key: key, size: size})
		return int32(len(files) - 1)
	}
	var events []int32
	var hot []int32
	for i := 0; i < 10; i++ {
		id := add(fmt.Sprintf("s%02d", i), 100)
		events = append(events, id)
		if i < 3 {
			hot = append(hot, id)
		}
	}
	// 120 hot touches cross the halving threshold (128 weighted adds
	// at width 6): the cold entries halve to zero, the hot ones survive.
	for r := 0; r < 40; r++ {
		events = append(events, hot...)
	}
	big := add("big", 3000)
	events = append(events, big)

	runMode := func(sizeMode string, sizeFrac float64, sizeThresh uint8, sizeSpec string) (fills, rejects, evictions int64) {
		cfg := base
		cfg.sizeMode, cfg.sizeFrac, cfg.sizeThresh, cfg.sizeSpec = sizeMode, sizeFrac, sizeThresh, sizeSpec
		_, _, _, res := driveSim(cfg, files, events)
		return res.fillsStored, res.fillsReject, res.evictions
	}

	// off: the production compare admits (candidate est beats the
	// aged-out victim) and the fill evicts all ten entries.
	fills, rejects, evict := runMode("", 0, 0, "")
	if fills != 11 || rejects != 0 || evict != 10 {
		t.Fatalf("off: fills=%d rejects=%d evict=%d, want 11/0/10", fills, rejects, evict)
	}
	for _, tc := range []struct {
		name string
		mode string
		frac float64
		th   uint8
	}{{"hot", "hot", 0, 0}, {"th", "th", 0.25, 3}, {"prot", "prot", 0.10, 0}} {
		fills, rejects, evict = runMode(tc.mode, tc.frac, tc.th, tc.name)
		if fills != 10 || rejects != 1 || evict != 0 {
			t.Errorf("%s: fills=%d rejects=%d evict=%d, want 10/1/0 (must refuse the whole-shard candidate)",
				tc.name, fills, rejects, evict)
		}
	}
	// The fraction gate, not the guard, decides: a threshold above the
	// candidate's share of the quota leaves production behavior intact.
	fills, rejects, evict = runMode("th", 0.99, 3, "th0.99:3")
	if fills != 11 || rejects != 0 || evict != 10 {
		t.Errorf("th0.99:3: fills=%d rejects=%d evict=%d, want 11/0/10 (frac gate inactive)", fills, rejects, evict)
	}
}

func TestParseSizeMode(t *testing.T) {
	for _, tc := range []struct {
		spec string
		want simConfig
		err  bool
	}{
		{spec: ""},
		{spec: "off"},
		{spec: "hot", want: simConfig{sizeMode: "hot", sizeSpec: "hot"}},
		{spec: "th0.10:4", want: simConfig{sizeMode: "th", sizeFrac: 0.10, sizeThresh: 4, sizeSpec: "th0.10:4"}},
		{spec: "prot0.25", want: simConfig{sizeMode: "prot", sizeFrac: 0.25, sizeSpec: "prot0.25"}},
		{spec: "warm", err: true},
		{spec: "th0.10", err: true},   // missing threshold
		{spec: "th2:4", err: true},    // fraction > 1
		{spec: "th0.1:16", err: true}, // threshold over saturation
		{spec: "prot0", err: true},    // fraction must be positive
	} {
		var got simConfig
		err := parseSizeMode(tc.spec, &got)
		if tc.err {
			if err == nil {
				t.Errorf("parseSizeMode(%q): want error", tc.spec)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseSizeMode(%q): %v", tc.spec, err)
			continue
		}
		want := tc.want
		want.sizeSpec = tc.spec
		if got != want {
			t.Errorf("parseSizeMode(%q) = %+v, want %+v", tc.spec, got, want)
		}
	}
}
