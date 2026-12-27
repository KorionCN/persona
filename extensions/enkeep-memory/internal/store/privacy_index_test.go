package store

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
)

type stubColdStore struct {
	gen     uint64
	entries []*entry.Entry
	stream  func(fn func(e *entry.Entry) error) error
}

func (c *stubColdStore) Manifest() *ColdManifest { return &ColdManifest{Generation: c.gen} }
func (c *stubColdStore) LookupEntry(id string) (*entry.Entry, bool, error) {
	for _, e := range c.entries {
		if e.ID == id {
			return e, true, nil
		}
	}
	return nil, false, nil
}
func (c *stubColdStore) LookupPersonEntries([]string, map[string]bool) ([]*entry.Entry, error) {
	return nil, nil
}
func (c *stubColdStore) StreamEntries(fn func(e *entry.Entry) error) error {
	if c.stream != nil {
		return c.stream(fn)
	}
	for _, e := range c.entries {
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}
func (c *stubColdStore) StreamDigestBodies(func(string, []Point, []string) error) error { return nil }

func TestPrivacyIndex_GraphClosure_L1_L3_L4_O1_O2_AndMixedWorkMethod(t *testing.T) {
	st := &State{
		DomainRelabelVersion: 1,
		Entries: map[string]*entry.Entry{
			// L1: hot work container backed by cold health member.
			"hot-cont-l1": {ID: "hot-cont-l1", Facet: entry.World, Domain: entry.Work, Members: []string{"cold-health-l1"}},
			// L3: hot container backed by cold Retired health member + depth-3 chain + dangling member.
			"hot-cont-l3-ret":  {ID: "hot-cont-l3-ret", Facet: entry.Workflow, Domain: entry.Work, Members: []string{"cold-ret-health"}},
			"hot-cont-l3-d3":   {ID: "hot-cont-l3-d3", Facet: entry.World, Domain: entry.Work, Members: []string{"cold-mid-1"}},
			"hot-cont-l3-miss": {ID: "hot-cont-l3-miss", Facet: entry.World, Domain: entry.Work, Members: []string{"does-not-exist"}},
			"hot-cont-l3-wrng": {ID: "hot-cont-l3-wrng", Facet: entry.World, Domain: entry.Work, Members: []string{"wrong-entry"}},
			"wrong-entry":      {ID: "wrong-entry", Facet: entry.World, Domain: entry.Work, Verdicts: []entry.Verdict{{Mark: "wrong"}}},
			"deleted-entry":    {ID: "deleted-entry", Facet: entry.World, Domain: entry.Work, Deleted: true},
			// L4: work entry merged into life target, and dangling merged_into.
			"hot-merged-l4":       {ID: "hot-merged-l4", Facet: entry.World, Domain: entry.Work, MergedInto: "cold-life-target"},
			"hot-merged-dangling": {ID: "hot-merged-dangling", Facet: entry.World, Domain: entry.Work, MergedInto: "missing-target"},
			// Work-method mixed work+life stays work (flagged), non-work-method mixed escalates to life,
			// work-method mixed with health strictly escalates to health.
			"wm-mixed-ok":      {ID: "wm-mixed-ok", Facet: entry.Workflow, Domain: entry.Work, Members: []string{"hot-work-leaf", "cold-life-target"}},
			"nonwm-mixed-life": {ID: "nonwm-mixed-life", Facet: entry.World, Domain: entry.Work, Members: []string{"hot-work-leaf", "cold-life-target"}},
			"wm-mixed-health":  {ID: "wm-mixed-health", Facet: entry.Workflow, Domain: entry.Work, Members: []string{"hot-work-leaf", "cold-health-l1"}},
			"hot-work-leaf":    {ID: "hot-work-leaf", Facet: entry.Workflow, Domain: entry.Work, Text: "deploy checklist"},
		},
		coldStore: &stubColdStore{
			gen: 7,
			entries: []*entry.Entry{
				{ID: "cold-health-l1", Facet: entry.World, Domain: entry.Health},
				{ID: "cold-ret-health", Facet: entry.World, Domain: entry.Health, Status: entry.Retired},
				{ID: "cold-mid-1", Facet: entry.World, Domain: entry.Work, Members: []string{"cold-mid-2"}},
				{ID: "cold-mid-2", Facet: entry.World, Domain: entry.Work, Members: []string{"cold-leaf-life"}},
				{ID: "cold-leaf-life", Facet: entry.World, Domain: entry.Life},
				{ID: "cold-life-target", Facet: entry.World, Domain: entry.Life},
				// O2: pure cold work entry remains known work_or_general.
				{ID: "cold-work-o2", Facet: entry.Workflow, Domain: entry.Work, Text: "release checklist"},
			},
		},
	}

	idx, audit, err := BuildPrivacyIndexWithAudit(st, nil, true)
	if err != nil {
		t.Fatalf("BuildPrivacyIndexWithAudit: %v", err)
	}

	want := map[string]entry.PrivacyTier{
		"hot-cont-l1":         entry.PrivacyOwnerHealth,
		"hot-cont-l3-ret":     entry.PrivacyOwnerHealth,
		"hot-cont-l3-d3":      entry.PrivacyOwnerLife,
		"hot-cont-l3-miss":    entry.PrivacyOwnerLife,
		"hot-cont-l3-wrng":    entry.PrivacyOwnerLife,
		"hot-merged-l4":       entry.PrivacyOwnerLife,
		"hot-merged-dangling": entry.PrivacyOwnerLife,
		"wm-mixed-ok":         entry.PrivacyWorkOrGeneral,
		"nonwm-mixed-life":    entry.PrivacyOwnerLife,
		"wm-mixed-health":     entry.PrivacyOwnerHealth,
		"hot-work-leaf":       entry.PrivacyWorkOrGeneral,
		"cold-work-o2":        entry.PrivacyWorkOrGeneral,
	}
	for id, wantTier := range want {
		got, ok := idx.Lookup(id)
		if !ok || got != wantTier {
			t.Errorf("Lookup(%q) = (%q, %v), want (%q, true)", id, got, ok, wantTier)
		}
	}
	if !audit["wm-mixed-ok"].MixedWorkLifeKept {
		t.Errorf("wm-mixed-ok should be flagged MixedWorkLifeKept for blind audit")
	}

	// Distinguish missing/deleted/wrong (ok=false) from known work (ok=true).
	for _, unknownID := range []string{"does-not-exist", "wrong-entry", "deleted-entry"} {
		if got, ok := idx.Lookup(unknownID); ok || got != entry.PrivacyUnset {
			t.Errorf("Lookup(%q) = (%q, %v), want (unset, false)", unknownID, got, ok)
		}
	}

	// O1: persistence round-trip and invalidation on relabel/coldGen/spaceDomains change.
	dir := t.TempDir()
	if err := idx.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := LoadPrivacyIndex(dir)
	if err != nil {
		t.Fatalf("LoadPrivacyIndex: %v", err)
	}
	if !loaded.Matches(1, 7, "") || loaded.Matches(2, 7, "") || loaded.Matches(1, 8, "") || loaded.Matches(1, 7, "abc") {
		t.Fatalf("Matches validation failed on loaded index: %+v", loaded)
	}
	for id, wantTier := range want {
		if got, ok := loaded.Lookup(id); !ok || got != wantTier {
			t.Errorf("loaded Lookup(%q) = (%q, %v), want (%q, true)", id, got, ok, wantTier)
		}
	}
	if _, ok := loaded.Lookup("does-not-exist"); ok {
		t.Errorf("loaded Lookup(missing) unexpectedly returned ok=true")
	}
}

func TestPrivacyIndex_Scale83kPerformanceAndMemory(t *testing.T) {
	const (
		nHot  = 32500
		nCold = 50500
		total = nHot + nCold
	)
	hot := make(map[string]*entry.Entry, nHot)
	for i := 0; i < nHot; i++ {
		id := fmt.Sprintf("h-%06d", i)
		e := &entry.Entry{ID: id, Facet: entry.Workflow, Domain: entry.Work}
		if i%20 == 0 {
			e.Domain = entry.Life
		} else if i%400 == 1 {
			e.Domain = entry.Health
		}
		if i < 3000 {
			e.Members = []string{fmt.Sprintf("c-%06d", i*2), fmt.Sprintf("c-%06d", i*2+1)}
		}
		hot[id] = e
	}
	st := &State{
		DomainRelabelVersion: 1,
		Entries:              hot,
		coldStore: &stubColdStore{
			gen: 36,
			stream: func(fn func(e *entry.Entry) error) error {
				e := &entry.Entry{Facet: entry.World}
				for i := 0; i < nCold; i++ {
					e.ID = fmt.Sprintf("c-%06d", i)
					e.Domain = entry.Work
					e.MergedInto = ""
					e.Members = nil
					if i%22 == 0 {
						e.Domain = entry.Life
					} else if i%500 == 3 {
						e.Domain = entry.Health
					}
					if i < 3900 {
						e.Members = []string{fmt.Sprintf("c-%06d", 10000+i)}
					}
					if i >= 4000 && i < 4320 {
						e.MergedInto = fmt.Sprintf("c-%06d", i-4000)
					}
					if err := fn(e); err != nil {
						return err
					}
				}
				return nil
			},
		},
	}

	runtime.GC()
	runtime.GC()
	var mBefore, mPeak, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	t0 := time.Now()
	idx, err := BuildPrivacyIndex(st, nil)
	buildDur := time.Since(t0)
	if err != nil {
		t.Fatalf("BuildPrivacyIndex(83k): %v", err)
	}
	runtime.ReadMemStats(&mPeak)
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&mAfter)
	runtime.KeepAlive(st)
	runtime.KeepAlive(idx)
	var buildHeapDelta, buildRetainedDelta int64
	if mPeak.HeapAlloc > mBefore.HeapAlloc {
		buildHeapDelta = int64(mPeak.HeapAlloc - mBefore.HeapAlloc)
	}
	if mAfter.HeapAlloc > mBefore.HeapAlloc {
		buildRetainedDelta = int64(mAfter.HeapAlloc - mBefore.HeapAlloc)
	}

	if idx.KnownCount() != total {
		t.Fatalf("KnownCount = %d, want %d", idx.KnownCount(), total)
	}
	if buildDur >= 3*time.Second {
		t.Errorf("cold build took %v, want < 3s", buildDur)
	}
	if buildHeapDelta >= 15<<20 {
		t.Errorf("cold build heap delta = %.2f MiB, want < 15 MiB", float64(buildHeapDelta)/(1<<20))
	}

	dir := t.TempDir()
	if err := idx.Save(dir); err != nil {
		t.Fatalf("Save(83k): %v", err)
	}
	// Release source state and original index before measuring warm load time and resident heap.
	st = nil
	hot = nil
	idx = nil
	runtime.GC()
	runtime.GC()
	var wBefore, wAfter runtime.MemStats
	runtime.ReadMemStats(&wBefore)
	t1 := time.Now()
	loaded, err := LoadPrivacyIndex(dir)
	warmDur := time.Since(t1)
	if err != nil {
		t.Fatalf("LoadPrivacyIndex(83k): %v", err)
	}
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&wAfter)
	runtime.KeepAlive(loaded)
	var residentDelta int64
	if wAfter.HeapAlloc > wBefore.HeapAlloc {
		residentDelta = int64(wAfter.HeapAlloc - wBefore.HeapAlloc)
	}
	if loaded.KnownCount() != total {
		t.Fatalf("loaded KnownCount = %d, want %d", loaded.KnownCount(), total)
	}
	if warmDur >= 50*time.Millisecond {
		t.Errorf("warm load took %v, want < 50ms", warmDur)
	}
	if residentDelta >= 3<<20 {
		t.Errorf("warm resident heap = %.2f MiB, want < 3 MiB", float64(residentDelta)/(1<<20))
	}
	// Spot-check lookups on loaded index.
	if tier, ok := loaded.Lookup("h-000001"); !ok || tier != entry.PrivacyOwnerHealth {
		t.Errorf("loaded Lookup(h-000001) = (%q, %v), want (owner_health, true)", tier, ok)
	}
	if tier, ok := loaded.Lookup("c-049999"); !ok || tier != entry.PrivacyWorkOrGeneral {
		t.Errorf("loaded Lookup(c-049999) = (%q, %v), want (work_or_general, true)", tier, ok)
	}
	if _, ok := loaded.Lookup("missing-id"); ok {
		t.Errorf("loaded Lookup(missing-id) = true, want false")
	}
	t.Logf("83k scale: build=%v build_heap_delta=%.2fMiB build_retained=%.2fMiB warm_load=%v resident=%.2fMiB non_work=%d",
		buildDur, float64(buildHeapDelta)/(1<<20), float64(buildRetainedDelta)/(1<<20), warmDur, float64(residentDelta)/(1<<20), len(loaded.NonWork))
}
