package store

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/people"
)

// RewriteColdEntries streams the committed cold entries segment, applies mutate
// to each entry in place, and if at least one entry changed, atomically commits
// a new cold generation rewriting only entries, person_index, and entries_index
// while preserving evidence, digest_bodies, and template_refs segments untouched.
func (s *Store) RewriteColdEntries(mutate func(e *entry.Entry) bool) (int, error) {
	if s == nil || mutate == nil {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cold == nil || s.cold.man == nil || s.coldFlattened {
		return 0, nil
	}
	oldMan := s.cold.man
	var coldEntries []*entry.Entry
	changed := 0
	if err := s.cold.streamSegment(coldKindEntries, false, func(line []byte) error {
		e := &entry.Entry{}
		if err := json.Unmarshal(line, e); err != nil {
			return err
		}
		if mutate(e) {
			changed++
		}
		coldEntries = append(coldEntries, e)
		return nil
	}); err != nil {
		return 0, fmt.Errorf("rewrite cold entries: read entries: %w", err)
	}
	if changed == 0 {
		return 0, nil
	}

	type segRange struct {
		off int64
		n   int
	}
	evLoc := make(map[string]segRange, len(coldEntries))
	if oldMan.segment(coldKindEvidence) != nil {
		if err := s.cold.streamSegmentWithOffset(coldKindEvidence, func(off int64, line []byte) error {
			if id := extractColdRecordID(line); id != "" {
				if _, exists := evLoc[id]; !exists {
					evLoc[id] = segRange{off: off, n: len(line)}
				}
			}
			return nil
		}); err != nil {
			return 0, fmt.Errorf("rewrite cold entries: scan evidence offsets: %w", err)
		}
	}

	coldByID := make(map[string]*entry.Entry, len(coldEntries))
	for _, e := range coldEntries {
		coldByID[e.ID] = e
	}
	personIDs := map[string]map[string]bool{}
	addPersonEntry := func(p, id string) {
		if p == "" || id == "" || coldByID[id] == nil {
			return
		}
		if personIDs[p] == nil {
			personIDs[p] = map[string]bool{}
		}
		personIDs[p][id] = true
	}
	for _, e := range coldEntries {
		if e.Facet == entry.People && e.Person != "" {
			addPersonEntry(e.Person, e.ID)
			if e.Grain != entry.Action {
				for _, mid := range e.Members {
					addPersonEntry(e.Person, mid)
				}
			}
			for _, f := range e.Flags {
				if cid, ok := strings.CutPrefix(f, people.FlagConflict); ok {
					addPersonEntry(e.Person, cid)
				}
			}
		}
		if cm := e.Commitment; cm != nil {
			if cm.From == entry.WhoSelf && cm.To != "" {
				addPersonEntry(cm.To, e.ID)
			}
			if cm.To == entry.WhoSelf && cm.From != "" {
				addPersonEntry(cm.From, e.ID)
			}
		}
	}
	personKeys := make([]string, 0, len(personIDs))
	for p := range personIDs {
		personKeys = append(personKeys, p)
	}
	sort.Strings(personKeys)

	gen := oldMan.Generation + 1
	man := &ColdManifest{
		Version:    oldMan.Version,
		Generation: gen,
		Policy:     oldMan.Policy,
		AsOf:       oldMan.AsOf,
		WrittenAt:  time.Now().UTC().Format(time.RFC3339),
		Counts:     oldMan.Counts,
	}
	if man.Version == 0 {
		man.Version = ColdFormatVersion
	}
	man.Counts.Entries = len(coldEntries)
	man.Counts.PersonKeys = len(personKeys)
	man.Counts.ByStatus = map[string]int{}
	man.Counts.Pageable = 0
	for _, e := range coldEntries {
		man.Counts.ByStatus[string(e.Status)]++
		if coldWithheld(s.S, e) {
			man.Counts.Pageable++
		}
	}

	entryLoc := make(map[string]segRange, len(coldEntries))
	var created []string
	cleanup := func() {
		for _, p := range created {
			_ = os.Remove(p)
		}
	}

	writeKind := func(kind string, n int, fn func(w io.Writer) error) error {
		seg, fresh, err := s.writeColdSegment(kind, gen, n, oldMan.segment(kind), fn)
		if err != nil {
			return err
		}
		if fresh {
			created = append(created, filepath.Join(s.coldDir(), seg.File))
		}
		man.Segments = append(man.Segments, seg)
		return nil
	}

	if err := writeKind(coldKindEntries, len(coldEntries), func(w io.Writer) error {
		var off int64
		for _, e := range coldEntries {
			cp := *e
			cp.MemberSummary = nil
			if len(cp.Evidence) > 0 {
				cp.Evidence = nil
			}
			n, err := writeColdLineN(w, &cp)
			if err != nil {
				return err
			}
			entryLoc[e.ID] = segRange{off: off, n: n}
			off += int64(n)
		}
		return nil
	}); err != nil {
		cleanup()
		return 0, err
	}

	for _, keepKind := range []string{coldKindEvidence, coldKindDigests, coldKindTemplate} {
		if seg := oldMan.segment(keepKind); seg != nil {
			man.Segments = append(man.Segments, *seg)
		}
	}

	if err := writeKind(coldKindPersonIndex, len(personKeys), func(w io.Writer) error {
		for _, p := range personKeys {
			ids := personIDs[p]
			locs := make([]coldPersonLoc, 0, len(ids))
			for id := range ids {
				er, ok := entryLoc[id]
				if !ok {
					continue
				}
				loc := coldPersonLoc{ID: id, EO: er.off, EL: er.n}
				if vr, ok := evLoc[id]; ok {
					loc.VO = vr.off
					loc.VL = vr.n
				}
				locs = append(locs, loc)
			}
			sort.Slice(locs, func(i, j int) bool { return locs[i].EO < locs[j].EO })
			if err := writeColdLine(w, coldPersonRec{
				P:    p,
				N:    norm.Q(people.CanonicalName(p)),
				Locs: locs,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		cleanup()
		return 0, err
	}

	if err := writeKind(coldKindEntriesIndex, len(coldEntries), func(w io.Writer) error {
		recs := make([]coldEntriesIndexRecord, 0, len(coldEntries))
		for _, e := range coldEntries {
			er, ok := entryLoc[e.ID]
			if !ok {
				continue
			}
			rec := coldEntriesIndexRecord{id: e.ID, entryOff: er.off, entryLen: er.n}
			if vr, ok := evLoc[e.ID]; ok {
				rec.evOff = vr.off
				rec.evLen = vr.n
			}
			recs = append(recs, rec)
		}
		return writeColdEntriesIndex(w, recs)
	}); err != nil {
		cleanup()
		return 0, err
	}

	mb, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		cleanup()
		return 0, err
	}
	if err := writeAtomic(filepath.Join(s.coldDir(), ColdManifestName), append(mb, '\n')); err != nil {
		cleanup()
		return 0, err
	}

	s.cold = &segColdStore{dir: s.coldDir(), man: man}
	s.S.coldStore = s.cold
	s.S.coldPageable = man.Counts.Pageable
	s.S.privacyIdx = nil

	keepFiles := map[string]bool{}
	for _, seg := range man.Segments {
		keepFiles[seg.File] = true
	}
	for _, seg := range oldMan.Segments {
		if !keepFiles[seg.File] {
			_ = os.Remove(filepath.Join(s.coldDir(), seg.File))
		}
	}
	return changed, nil
}
