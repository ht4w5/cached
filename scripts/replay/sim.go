// The offline replay core: an in-memory, single-threaded mirror of the
// W-TinyLFU retention policy (internal/infra/memorycache, ADR-0001)
// and the reserve-before-read hard cap (ADR-0002). Behavior must stay
// identical to the real package: shared constants are imported
// (memorycache.WeightUnit, domain.EntryOverhead), the hash and shard
// routing mirror memorycache.hash64 and Cache.shard byte for byte, and
// parity_test.go fails the build when either side drifts. What the
// replay approximates by design (immediate fill commits, zero-delta
// origins, no revalidation) is a documented dataset limitation, not a
// policy difference — see docs/replay.md.
package main

import (
	"fmt"
	"math"
	"math/bits"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

const (
	goldenRatio = 0x9E3779B97F4A7C15
	// weightUnit is the byte-weighted sketch increment unit
	// (ADR-0001), imported from the policy so the sim cannot drift.
	weightUnit = int64(memorycache.WeightUnit)
	// entryOverhead is the fixed per-entry accounting charge, imported
	// from the domain the real cache bills against.
	entryOverhead = int64(domain.EntryOverhead)
)

type fileInfo struct {
	size      int64
	accounted int64
	h64       uint64
	shard32   uint32
}

type node struct {
	id        int32
	accounted int64
	seg       uint8 // 0 window, 1 probation, 2 protected
	prev      *node
	next      *node
	inCache   bool
	small     bool
}

type list struct {
	head, tail *node
	bytes      int64
}

func (l *list) pushFront(n *node) {
	l.bytes += n.accounted
	n.prev = nil
	n.next = l.head
	if l.head != nil {
		l.head.prev = n
	} else {
		l.tail = n
	}
	l.head = n
}

func (l *list) remove(n *node) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		l.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		l.tail = n.prev
	}
	n.prev, n.next = nil, nil
	l.bytes -= n.accounted
}

func (l *list) moveToFront(n *node) {
	if l.head == n {
		return
	}
	// unlink without changing bytes
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		l.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		l.tail = n.prev
	}
	n.prev = nil
	n.next = l.head
	if l.head != nil {
		l.head.prev = n
	} else {
		l.tail = n
	}
	l.head = n
}

type sketch struct {
	rows      [4][]byte // packed counters, low nibble = even cell, high = odd
	mask      uint64    // cells-per-row minus one (a power of two)
	agingAdds uint64    // weighted additions per halving
	adds      uint64    // weighted additions since the last halving

	// buggy holds a parallel sketch updated with the pre-fix unmasked
	// nibble increment when audit is enabled (-sketch-audit); nil otherwise.
	buggy [4][]byte
	audit *sketchAudit
}

// sketchAudit accumulates the comparison between the fixed masked sketch
// and the legacy unmasked nibble increment over one replay config.
type sketchAudit struct {
	writes     uint64 // total cell writes across the four rows
	evenWrites uint64 // writes targeting an even cell (low nibble)
	polluted   uint64 // even-cell writes whose odd byte-neighbor was nonzero
	wraps      uint64 // even-cell additions that wrapped uint8 in the old add
	checks     uint64 // estimate comparisons between the two sketches
	diffs      uint64 // comparisons where buggy != masked
	over       uint64 // buggy > masked
	under      uint64 // buggy < masked
	maxDiff    uint8
}

// recordWrite updates one legacy unmasked nibble and records whether the
// write was polluted by a nonzero odd neighbor (or wrapped uint8 like the
// old byte addition did). shift == 0 is the even cell.
func (a *sketchAudit) recordWrite(b *byte, shift uint, inc uint8) {
	a.writes++
	if shift == 0 {
		a.evenWrites++
		old := *b
		if old>>4 != 0 {
			a.polluted++
		}
		if uint16(old)+uint16(inc) > 0xFF {
			a.wraps++
		}
	}
	// Legacy pre-mask arithmetic: read the whole shifted byte (so an even
	// cell includes its odd neighbor) and add in uint8 before saturating.
	v := (*b >> shift) + inc
	if v > 0x0F {
		v = 0x0F
	}
	*b = (*b &^ (0x0F << shift)) | (v << shift)
}

func newSketch(widthBits int, agingAdds uint64, audit *sketchAudit) sketch {
	cells := uint64(1) << uint(widthBits)
	if agingAdds == 0 {
		agingAdds = (cells * 4) / 2
	}
	s := sketch{mask: cells - 1, agingAdds: agingAdds, audit: audit}
	for i := range s.rows {
		s.rows[i] = make([]byte, cells/2)
		if audit != nil {
			s.buggy[i] = make([]byte, cells/2)
		}
	}
	return s
}

func (s *sketch) add(h uint64, inc uint8) {
	for r := uint64(0); r < 4; r++ {
		idx := (h + r*goldenRatio) & s.mask
		b := &s.rows[r][idx>>1]
		shift := (idx & 1) * 4
		// Byte-identical to memorycache's add: mask the target nibble
		// before adding, so the neighboring cell sharing the byte
		// never leaks into this increment.
		v := ((*b >> shift) & 0x0F) + inc
		if v > 0x0F {
			v = 0x0F
		}
		*b = (*b &^ (0x0F << shift)) | (v << shift)
		if s.audit != nil {
			s.audit.recordWrite(&s.buggy[r][idx>>1], uint(shift), inc)
		}
	}
	s.adds += uint64(inc)
	if s.adds >= s.agingAdds {
		s.halve()
		s.adds = 0
	}
}

func (s *sketch) estimate(h uint64) uint8 {
	est := uint8(0x0F)
	for r := uint64(0); r < 4; r++ {
		idx := (h + r*goldenRatio) & s.mask
		v := (s.rows[r][idx>>1] >> ((idx & 1) * 4)) & 0x0F
		if v < est {
			est = v
		}
	}
	if s.audit != nil {
		buggy := uint8(0x0F)
		for r := uint64(0); r < 4; r++ {
			idx := (h + r*goldenRatio) & s.mask
			v := (s.buggy[r][idx>>1] >> ((idx & 1) * 4)) & 0x0F
			if v < buggy {
				buggy = v
			}
		}
		s.audit.checks++
		if buggy != est {
			s.audit.diffs++
			if buggy > est {
				s.audit.over++
			} else {
				s.audit.under++
			}
			d := buggy - est
			if est > buggy {
				d = est - buggy
			}
			if d > s.audit.maxDiff {
				s.audit.maxDiff = d
			}
		}
	}
	return est
}

func halveRows(rows *[4][]byte) {
	for _, row := range rows {
		for i, b := range row {
			row[i] = (b >> 1) & 0x77
		}
	}
}

// halve halves every counter, rounding down: yesterday's popularity
// ages out. Both nibbles shift toward zero; the mask drops the bit
// that leaks across the nibble boundary.
func (s *sketch) halve() {
	halveRows(&s.rows)
	if s.audit != nil {
		halveRows(&s.buggy)
	}
}

type shard struct {
	quota      int64
	sk         sketch
	lists      [3]list
	smallBytes int64
}

func (s *shard) held() int64 { return s.lists[0].bytes + s.lists[1].bytes + s.lists[2].bytes }

func (s *shard) victim() *node {
	for i := 0; i < 3; i++ {
		if s.lists[i].tail != nil {
			return s.lists[i].tail
		}
	}
	return nil
}

func (s *shard) mainTail() *node {
	if s.lists[1].tail != nil {
		return s.lists[1].tail
	}
	return s.lists[2].tail
}

// peekVictims walks the eviction order — window tail to head, then
// probation, then protected, exactly as the reserve loop would take
// them — accumulating bytes and calling visit for each entry the fill
// would evict, stopping once the shard would hold need. It never
// mutates the lists: it is the size-aware admission prototypes' view
// of the eviction set a candidate would cause.
func (s *shard) peekVictims(need int64, visit func(v *node, seg uint8) bool) {
	evicted := int64(0)
	for i := 0; i < 3; i++ {
		for n := s.lists[i].tail; n != nil; n = n.prev {
			if s.held()-evicted+need <= s.quota {
				return
			}
			evicted += n.accounted
			if !visit(n, uint8(i)) {
				return
			}
		}
	}
}

// sizeAdmitOK applies the size-aware admission prototype on top of the
// production greedy byte-density admission test (or the sim's explicit
// off/greedyval mode), which has already passed — the guards are
// additional constraints, never looser than production. Sim-only
// (plans/24h-replay-tuning.md item 3); production admission has none of
// these size guards, and adopting a mode requires replay evidence plus
// an ADR-0001 pass first.
func sizeAdmitOK(cfg simConfig, s *shard, fi *fileInfo, files []fileInfo) bool {
	candEst := s.sk.estimate(fi.h64)
	switch cfg.sizeMode {
	case sizeAdmissionHot:
		// Don't evict anyone hotter than the candidate: beat the max
		// estimate over the whole eviction set the fill would cause.
		maxEst := uint8(0)
		s.peekVictims(fi.accounted, func(v *node, _ uint8) bool {
			if e := s.sk.estimate(files[v.id].h64); e > maxEst {
				maxEst = e
			}
			return true
		})
		return candEst > maxEst
	case sizeAdmissionTh:
		// Candidates above a fraction of the shard quota must also
		// have proven themselves: a minimum sketch estimate.
		if fi.accounted > int64(cfg.sizeFrac*float64(s.quota)) {
			return candEst >= cfg.sizeThresh
		}
		return true
	case sizeAdmissionProt:
		// Protected entries are the proven ones: an oversized
		// candidate may not demote any of them.
		if fi.accounted > int64(cfg.sizeFrac*float64(s.quota)) {
			ok := true
			s.peekVictims(fi.accounted, func(_ *node, seg uint8) bool {
				if seg == 2 {
					ok = false
					return false
				}
				return true
			})
			return ok
		}
		return true
	}
	return true
}

// greedyAdmitOK decides a pressured admission by comparing estimated
// byte value over the full eviction set a fill would cause.
// greedydensity (production default) compares estimated bytes served
// per accounted cache byte against the eviction set's average; greedyval
// is a sim-only total-value prototype. off never calls this, preserving
// the legacy single-victim compare for comparison runs.
func greedyAdmitOK(cfg simConfig, s *shard, fi *fileInfo, files []fileInfo) bool {
	candVal := float64(s.sk.estimate(fi.h64)) * float64(fi.size)
	var victimVal, victimBytes float64
	saw := false
	s.peekVictims(fi.accounted, func(v *node, _ uint8) bool {
		saw = true
		vf := &files[v.id]
		victimVal += float64(s.sk.estimate(vf.h64)) * float64(vf.size)
		victimBytes += float64(v.accounted)
		return true
	})
	if !saw {
		return true // nothing stored to evict; reserve will cap-refuse
	}
	switch cfg.greedyMode {
	case greedyVal:
		return candVal > victimVal
	case greedyProduction:
		if victimBytes <= 0 || fi.accounted <= 0 {
			return true
		}
		return candVal/float64(fi.accounted) > victimVal/victimBytes
	}
	return true
}

// Admission-mode selectors (simConfig parsing and the replay tests).
type greedyMode string

const (
	greedyProduction greedyMode = "greedydensity"
	greedyOff        greedyMode = "off"
	greedyVal        greedyMode = "greedyval"
)

type sizeAdmissionMode string

const (
	sizeAdmissionOff  sizeAdmissionMode = "" // zero value; spec "off" normalizes here
	sizeAdmissionHot  sizeAdmissionMode = "hot"
	sizeAdmissionTh   sizeAdmissionMode = "th"
	sizeAdmissionProt sizeAdmissionMode = "prot"
)

type simConfig struct {
	capGiB          float64
	shards          int
	weight          string
	weightKind      uint8 // resolved by prepareWeight
	weightCap       uint8 // hybridcapK cap
	maxEntryGiB     float64
	sketchBits      int
	sketchAgingAdds uint64 // 0 = legacy width-derived cells/2
	windowRatio     float64
	protRatio       float64
	syncFillMiB     float64
	largeShards     int     // optional two-tier: >0 = number of large-quota shards
	largeQuotaGiB   float64 // optional two-tier: quota of each large shard

	// Admission-weight normalization prototypes (plans/cache-tuning-followups.md
	// item 3): sim-only, never in the production policy.
	smallBudgetFrac float64 // smallbudgetF: share of shard quota reserved for small entries
	smallThreshold  int64   // smallbudgetF:T: size threshold in bytes

	// Size-aware admission prototype (plans/24h-replay-tuning.md
	// item 3): sim-only, NOT in the production policy. The zero value
	// (and "off") adds no size guard; production admission itself is
	// greedy byte-density, which parity_test.go pins against memorycache.
	sizeMode   sizeAdmissionMode // off (zero) | hot | th | prot
	sizeFrac   float64           // th/prot: candidates above this fraction of the shard quota
	sizeThresh uint8             // th: minimum sketch estimate for such candidates
	sizeSpec   string            // original spec text, for the result label

	// Greedy byte-density admission (production policy; off replays the
	// legacy single-victim compare; greedyval stays sim-only).
	greedyMode greedyMode // "" defaults to production greedydensity at run start

	// auditSketch enables the parallel legacy-unmasked sketch audit
	// (-sketch-audit) and prints an AUDIT row per config.
	auditSketch bool
}

type result struct {
	cfgName           string
	requests          int64
	hits              int64
	syncMiss          int64
	bypass            int64
	asyncReq          int64
	fillsStored       int64
	fillsReject       int64
	fillsCapFail      int64
	evictions         int64
	hitBytes          uint64 // HIT responses only
	ramBytes          uint64 // HIT + sync MISS served from RAM
	diskBytes         uint64 // BYPASS streamed from disk
	fillBytes         uint64 // full-file origin reads for stored fills
	bodyBytes         uint64
	finalEntries      int64
	finalAccounted    int64
	maxShardAccounted int64
	hourReq           [24]int64
	hourHit           [24]int64
	hourHitBytes      [24]uint64
	hourBody          [24]uint64
	sketchAudit       *sketchAudit
}

// hash64s mirrors memorycache.hash64 exactly (the sketch's cell
// hashing); parity_test.go pins the equivalence.
func hash64s(s string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 29
	return h
}

// hash32 mirrors the real cache's shard routing (Cache.shard: FNV-1a
// 32-bit, modulo the shard count); parity_test.go pins it.
func hash32(s string) uint32 {
	h := uint32(2166136261)
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

const (
	wkRequests uint8 = iota
	wkBytes
	wkHybrid
	wkHybridCap
	wkInvLog
)

// prepareWeight resolves the admission-weight mode (including the
// sim-only normalization prototypes) once per replay config.
func prepareWeight(cfg simConfig) (simConfig, error) {
	w := cfg.weight
	switch {
	case w == "requests":
		cfg.weightKind = wkRequests
	case w == "bytes":
		cfg.weightKind = wkBytes
	case w == "hybrid":
		cfg.weightKind = wkHybrid
	case strings.HasPrefix(w, "hybridcap"):
		k, err := strconv.Atoi(strings.TrimPrefix(w, "hybridcap"))
		if err != nil || k < 1 || k > 15 {
			return cfg, fmt.Errorf("weight %q: hybridcapK needs K 1..15", w)
		}
		cfg.weightKind, cfg.weightCap = wkHybridCap, uint8(k)
	case w == "invlog":
		cfg.weightKind = wkInvLog
	case strings.HasPrefix(w, "smallbudget"):
		rest := strings.TrimPrefix(w, "smallbudget")
		parts := strings.SplitN(rest, ":", 2)
		frac, err := strconv.ParseFloat(parts[0], 64)
		if err != nil || frac <= 0 || frac > 1 {
			return cfg, fmt.Errorf("weight %q: smallbudgetF needs F in (0,1] (optional :KiB threshold)", w)
		}
		threshold := int64(256 << 10)
		if len(parts) == 2 {
			kib, err := strconv.ParseInt(parts[1], 10, 64)
			if err != nil || kib <= 0 {
				return cfg, fmt.Errorf("weight %q: threshold must be positive KiB", w)
			}
			threshold = kib << 10
		}
		cfg.weightKind = wkHybrid
		cfg.smallBudgetFrac, cfg.smallThreshold = frac, threshold
	default:
		return cfg, fmt.Errorf("weight %q: want requests|bytes|hybrid|hybridcapK|invlog|smallbudgetF[:KiB]", w)
	}
	return cfg, nil
}

func accessWeight(cfg simConfig, accounted int64) uint8 {
	units := uint64(accounted / weightUnit)
	switch cfg.weightKind {
	case wkBytes:
		if units == 0 {
			return 1
		}
		if units > 15 {
			units = 15
		}
		return uint8(units)
	case wkHybrid, wkHybridCap:
		if units == 0 {
			return 1
		}
		v := uint64(bits.Len64(units))
		if cfg.weightKind == wkHybridCap && v > uint64(cfg.weightCap) {
			v = uint64(cfg.weightCap)
		}
		if v > 15 {
			v = 15
		}
		if v == 0 {
			v = 1
		}
		return uint8(v)
	case wkInvLog:
		denom := uint64(1)
		if units > 0 {
			denom = uint64(bits.Len64(units))
		}
		v := uint64(15) / denom
		if v < 1 {
			v = 1
		}
		if v > 15 {
			v = 15
		}
		return uint8(v)
	default:
		return 1
	}
}

func sketchWidthFor(widthBits, shards int) int {
	if shards <= 1 {
		return widthBits
	}
	shift := uint(bits.Len(uint(shards - 1)))
	w := widthBits - int(shift)
	if w < 4 {
		w = 4
	}
	return w
}

// replayTrace collects per-event decisions and the final state when
// tracing is non-nil; the dataset replay leaves it nil. parity_test.go
// enables it to compare the sim against the real memorycache package.
type replayTrace struct {
	classes   []uint8 // one decision class per replayed event, in order
	resident  []int32 // file ids resident at the end, shard then list order
	segs      []uint8 // segment of each resident id, parallel to resident
	shardHeld []int64 // per-shard accounted bytes at the end
}

// Decision classes, named by the outcome observable at the real
// cache's seam (Lookup/Fill/FillAlways): an unpinned fill the seam can
// only report as "not stored" is tcNotStored whether the sim counted
// it as an admission rejection or a quota failure — the parity test
// compares classes, not the sim's finer internal counters.
const (
	tcBypass    uint8 = iota // over max_entry_size: never considered for storage
	tcHit                    // served from a stored entry
	tcStored                 // miss, admitted and stored
	tcNotStored              // miss, refused (admission, or the shard quota)
	tcCapFail                // forced fill the shard quota refused (ErrCapRefused)
)

// tracing is the parity test's hook; nil during dataset replays.
var tracing *replayTrace

// trace records one event's decision class when tracing is enabled.
func trace(class uint8) {
	if tracing != nil {
		tracing.classes = append(tracing.classes, class)
	}
}

// pathOf maps a file id back to its dataset path; run()'s DUMP output
// and the loader's pin lookup share it.
var pathOf []string

func run(cfg simConfig, files []fileInfo, ids []int32, bodies []uint64, hours []uint8, nFiles int, pinSet map[int32]bool) result {
	cfg, err := prepareWeight(cfg)
	if err != nil {
		panic(err)
	}
	if cfg.greedyMode == "" {
		cfg.greedyMode = greedyProduction
	}
	var audit *sketchAudit
	if cfg.auditSketch {
		audit = &sketchAudit{}
	}
	nodes := make([]node, nFiles)
	smallN := cfg.shards
	largeN := cfg.largeShards
	totalN := smallN + largeN
	capBytes := int64(cfg.capGiB * float64(1<<30))
	largeQuota := int64(cfg.largeQuotaGiB * float64(1<<30))
	largeTotal := int64(largeN) * largeQuota
	smallTotal := capBytes - largeTotal
	if largeN == 0 {
		smallTotal = capBytes
	}
	smallQuota := smallTotal / int64(smallN)
	if smallQuota < 1 {
		panic("small quota invalid")
	}
	shards := make([]shard, totalN)
	perShardBits := sketchWidthFor(cfg.sketchBits, totalN)
	for i := range shards {
		q := smallQuota
		if largeN > 0 && i >= smallN {
			q = largeQuota
		}
		shards[i].quota = q
		shards[i].sk = newSketch(perShardBits, cfg.sketchAgingAdds, audit)
	}
	maxEntry := int64(cfg.maxEntryGiB * float64(1<<30))
	if cfg.maxEntryGiB >= 1e6 {
		maxEntry = math.MaxInt64
	}
	syncFillMax := int64(cfg.syncFillMiB * float64(1<<20))

	dump := os.Getenv("DUMP") != ""
	var hitsByID []int64
	var hitBytesByID []uint64
	if dump {
		hitsByID = make([]int64, nFiles)
		hitBytesByID = make([]uint64, nFiles)
	}
	cfgName := fmt.Sprintf("cap=%.0fG shards=%d weight=%s max=%.2fG bits=%d",
		cfg.capGiB, totalN, cfg.weight, cfg.maxEntryGiB, cfg.sketchBits)
	if cfg.sketchAgingAdds != 0 {
		cfgName += fmt.Sprintf(" aging=%d", cfg.sketchAgingAdds)
	}
	cfgName += fmt.Sprintf(" win=%.2f prot=%.2f sync=%.0fM",
		cfg.windowRatio, cfg.protRatio, cfg.syncFillMiB)
	if largeN > 0 {
		cfgName += fmt.Sprintf(" twoTier(small=%d*%.3fG,large=%d*%.2fG)", smallN, float64(smallQuota)/(1<<30), largeN, cfg.largeQuotaGiB)
	}
	if cfg.sizeMode != sizeAdmissionOff {
		cfgName += fmt.Sprintf(" sizeAdmit=%s", cfg.sizeSpec)
	}
	cfgName += fmt.Sprintf(" greedy=%s", cfg.greedyMode)
	res := result{cfgName: cfgName, sketchAudit: audit}

	for ei, id := range ids {
		fi := &files[id]
		body := bodies[ei]
		hour := hours[ei]
		res.requests++
		res.bodyBytes += body
		res.hourReq[hour]++
		res.hourBody[hour] += body
		n := &nodes[id]
		shardIdx := fi.shard32 % uint32(totalN)
		if largeN > 0 && fi.accounted > smallQuota {
			shardIdx = uint32(smallN) + (fi.shard32 % uint32(largeN))
		}
		s := &shards[shardIdx]
		if n.inCache {
			// HIT: Touch
			s.sk.add(fi.h64, accessWeight(cfg, fi.accounted))
			switch n.seg {
			case 0: // window
				s.lists[0].moveToFront(n)
			case 2: // protected
				s.lists[2].moveToFront(n)
			case 1: // probation -> protected
				s.lists[1].remove(n)
				n.seg = 2
				s.lists[2].pushFront(n)
				windowBudget := int64(float64(s.quota) * cfg.windowRatio)
				protectedBudget := int64(float64(s.quota-windowBudget) * cfg.protRatio)
				for s.lists[2].bytes > protectedBudget && s.lists[2].head != s.lists[2].tail {
					d := s.lists[2].tail
					s.lists[2].remove(d)
					d.seg = 1
					s.lists[1].pushFront(d)
				}
			}
			res.hits++
			res.hitBytes += body
			if dump {
				hitsByID[id]++
				hitBytesByID[id] += body
			}
			res.ramBytes += body
			res.hourHit[hour]++
			res.hourHitBytes[hour] += body
			trace(tcHit)
			continue
		}
		// MISS path
		pinned := pinSet[id]
		if !pinned && fi.size > maxEntry {
			res.bypass++
			res.diskBytes += body
			trace(tcBypass)
			continue
		}
		// Admit: sketch add then compare if over quota
		s.sk.add(fi.h64, accessWeight(cfg, fi.accounted))
		admitted := true
		if !pinned && s.held()+fi.accounted > s.quota {
			if cfg.greedyMode != greedyOff {
				admitted = greedyAdmitOK(cfg, s, fi, files)
			} else {
				victim := s.victim()
				if victim != nil {
					admitted = s.sk.estimate(fi.h64) > s.sk.estimate(files[victim.id].h64)
				}
			}
			if admitted && cfg.sizeMode != sizeAdmissionOff {
				admitted = sizeAdmitOK(cfg, s, fi, files)
			}
		}
		// Sim-only small-object admission budget: reserve a share of
		// the shard quota for entries at or below the size threshold by
		// capping large-entry bytes at (1-F)*quota.
		if !pinned && admitted && cfg.smallBudgetFrac > 0 && fi.size > cfg.smallThreshold {
			largeCap := int64((1 - cfg.smallBudgetFrac) * float64(s.quota))
			if s.held()-s.smallBytes+fi.accounted > largeCap {
				admitted = false
			}
		}
		if !admitted {
			res.fillsReject++
			res.bypass++
			res.diskBytes += body
			trace(tcNotStored)
			continue
		}
		// reserve-before-read eviction
		stored := false
		if fi.accounted > s.quota {
			res.fillsCapFail++
			if pinned {
				trace(tcCapFail)
			} else {
				trace(tcNotStored)
			}
		} else {
			ok := true
			for s.held()+fi.accounted > s.quota {
				v := s.victim()
				if v == nil {
					ok = false
					break
				}
				// evict pressure
				if v.small {
					s.smallBytes -= v.accounted
					v.small = false
				}
				s.lists[v.seg].remove(v)
				v.inCache = false
				res.evictions++
			}
			if !ok {
				res.fillsCapFail++
				if pinned {
					trace(tcCapFail)
				} else {
					trace(tcNotStored)
				}
			} else {
				stored = true
			}
		}
		async := fi.size > syncFillMax
		if stored {
			// commit: insert window, spill
			n.id = id
			n.accounted = fi.accounted
			n.seg = 0
			n.prev, n.next = nil, nil
			n.inCache = true
			n.small = cfg.smallThreshold > 0 && fi.size <= cfg.smallThreshold
			if n.small {
				s.smallBytes += n.accounted
			}
			s.lists[0].pushFront(n)
			windowBudget := int64(float64(s.quota) * cfg.windowRatio)
			for s.lists[0].bytes > windowBudget && s.lists[0].tail != nil {
				cand := s.lists[0].tail
				mt := s.mainTail()
				if mt != nil && s.sk.estimate(files[cand.id].h64) < s.sk.estimate(files[mt.id].h64) {
					break
				}
				s.lists[0].remove(cand)
				cand.seg = 1
				s.lists[1].pushFront(cand)
			}
			res.fillsStored++
			res.fillBytes += uint64(fi.size)
			trace(tcStored)
			if async {
				res.asyncReq++
				res.bypass++
				res.diskBytes += body
			} else {
				res.syncMiss++
				res.ramBytes += body
			}
		} else {
			res.bypass++
			res.diskBytes += body
		}
	}
	for _, s := range shards {
		for i := 0; i < 3; i++ {
			for n := s.lists[i].head; n != nil; n = n.next {
				res.finalEntries++
			}
		}
		res.finalAccounted += s.held()
		if s.held() > res.maxShardAccounted {
			res.maxShardAccounted = s.held()
		}
		if tracing != nil {
			tracing.shardHeld = append(tracing.shardHeld, s.held())
			for i := 0; i < 3; i++ {
				for n := s.lists[i].head; n != nil; n = n.next {
					tracing.resident = append(tracing.resident, n.id)
					tracing.segs = append(tracing.segs, n.seg)
				}
			}
		}
	}
	if dump {
		type pair struct {
			id int32
			hb uint64
			h  int64
		}
		ps := make([]pair, 0, nFiles)
		for id := 0; id < nFiles; id++ {
			if hitBytesByID[id] > 0 {
				ps = append(ps, pair{int32(id), hitBytesByID[id], hitsByID[id]})
			}
		}
		if os.Getenv("DUMP") == "HITS" {
			sort.Slice(ps, func(i, j int) bool { return ps[i].h > ps[j].h })
		} else {
			sort.Slice(ps, func(i, j int) bool { return ps[i].hb > ps[j].hb })
		}
		for i := 0; i < len(ps) && i < 20; i++ {
			id := ps[i].id
			fmt.Printf("DUMP\t%012d\t%s\thits=%d\thitBytes=%.2fGB\tsize=%.1fMiB\n", ps[i].hb, pathOf[id], ps[i].h, float64(ps[i].hb)/(1<<30), float64(files[id].size)/(1<<20))
		}
	}
	return res
}
