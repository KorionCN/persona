package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
)

const (
	PrivacyIndexVersion  = 1
	PrivacyIndexFilename = "privacy-index.json"
)

type idHash128 [16]byte

func hashEntryID(id string) (h idHash128) {
	sum := sha256.Sum256([]byte(id))
	copy(h[:], sum[:16])
	return h
}

// PrivacyIndex is the compact persisted hot+cold privacy index (<2 MiB RAM for 83k entries).
// NonWork stores life/health IDs; Known stores sorted packed 16-byte SHA-256 prefixes of valid IDs
// so Lookup distinguishes missing/deleted/wrong entries (ok=false) from known work entries (ok=true).
type PrivacyIndex struct {
	Version          int                          `json:"version"`
	RelabelVersion   int                          `json:"relabel_version"`
	ColdGeneration   uint64                       `json:"cold_generation"`
	SpaceDomainsHash string                       `json:"space_domains_hash,omitempty"`
	NonWork          map[string]entry.PrivacyTier `json:"non_work,omitempty"`
	Known            []byte                       `json:"known_hashes_b64,omitempty"`
}

// PrivacyAuditInfo carries content-free classification diagnostics for privacy-stats.
type PrivacyAuditInfo struct {
	Tier              entry.PrivacyTier
	Reason            string
	MixedWorkLifeKept bool
}

func (idx *PrivacyIndex) KnownCount() int {
	if idx == nil {
		return 0
	}
	return len(idx.Known) / 16
}

func (idx *PrivacyIndex) Matches(relabelVer int, coldGen uint64, fp string) bool {
	return idx != nil && idx.Version == PrivacyIndexVersion && idx.RelabelVersion == relabelVer && idx.ColdGeneration == coldGen && idx.SpaceDomainsHash == fp
}

func (idx *PrivacyIndex) hasKnownHash(h idHash128) bool {
	n := len(idx.Known) / 16
	i := sort.Search(n, func(i int) bool { return bytes.Compare(idx.Known[i*16:i*16+16], h[:]) >= 0 })
	return i < n && bytes.Equal(idx.Known[i*16:i*16+16], h[:])
}

func (idx *PrivacyIndex) Lookup(rawID string) (entry.PrivacyTier, bool) {
	id := entry.BaseEntryID(rawID)
	if idx == nil || id == "" {
		return entry.PrivacyUnset, false
	}
	if t, ok := idx.NonWork[id]; ok && t.Valid() {
		return t, true
	}
	if idx.hasKnownHash(hashEntryID(id)) {
		return entry.PrivacyWorkOrGeneral, true
	}
	return entry.PrivacyUnset, false
}

func (idx *PrivacyIndex) Save(dir string) error {
	if idx == nil || dir == "" {
		return nil
	}
	idx.Version = PrivacyIndexVersion
	raw, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, PrivacyIndexFilename), raw)
}

func LoadPrivacyIndex(dir string) (*PrivacyIndex, error) {
	raw, err := os.ReadFile(filepath.Join(dir, PrivacyIndexFilename))
	if err != nil {
		return nil, err
	}
	var idx PrivacyIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return nil, err
	}
	if idx.Version != PrivacyIndexVersion || len(idx.Known)%16 != 0 {
		return nil, fmt.Errorf("invalid privacy index version=%d known_bytes=%d", idx.Version, len(idx.Known))
	}
	return &idx, nil
}

type privNode struct {
	id, reason                      string
	h, mergedInto                   idHash128
	workMethod, hasMerged, mixedKpt bool
	tier                            entry.PrivacyTier
	members                         []idHash128
}

func BuildPrivacyIndex(st *State, explicit map[string]string) (*PrivacyIndex, error) {
	idx, _, err := BuildPrivacyIndexWithAudit(st, explicit, false)
	return idx, err
}

func BuildPrivacyIndexWithAudit(st *State, explicit map[string]string, withAudit bool) (*PrivacyIndex, map[string]PrivacyAuditInfo, error) {
	if st == nil {
		return &PrivacyIndex{Version: PrivacyIndexVersion}, nil, nil
	}
	relabelVer := st.DomainRelabelVersion
	nonWork, tierByHash := make(map[string]entry.PrivacyTier, 256), make(map[idHash128]entry.PrivacyTier, 256)
	known := make([]idHash128, 0, len(st.Entries))
	var nodes []privNode
	var audit map[string]PrivacyAuditInfo
	if withAudit {
		audit = make(map[string]PrivacyAuditInfo, len(st.Entries))
	}
	visit := func(e *entry.Entry) error {
		if entry.IsUnknownBackingEntry(e) || e.ID == "" {
			return nil
		}
		h := hashEntryID(e.ID)
		known = append(known, h)
		own, reason := entry.ClassifyEntryOwn(e, relabelVer, explicit)
		if own != entry.PrivacyWorkOrGeneral && own.Valid() {
			nonWork[e.ID], tierByHash[h] = own, own
		}
		if withAudit {
			audit[e.ID] = PrivacyAuditInfo{Tier: own, Reason: reason}
		}
		mi := entry.BaseEntryID(e.MergedInto)
		if mi == e.ID {
			mi = ""
		}
		if mi == "" && len(e.Members) == 0 {
			return nil
		}
		n := privNode{id: e.ID, h: h, workMethod: entry.IsWorkMethodFacet(e.Facet), tier: own, reason: reason, hasMerged: mi != ""}
		if mi != "" {
			n.mergedInto = hashEntryID(mi)
		}
		for _, raw := range e.Members {
			if mid := entry.BaseEntryID(raw); mid != "" && mid != e.ID {
				n.members = append(n.members, hashEntryID(mid))
			}
		}
		nodes = append(nodes, n)
		return nil
	}
	for _, e := range st.Entries {
		_ = visit(e)
	}
	if err := st.StreamColdEntries(false, visit); err != nil {
		return nil, nil, err
	}
	slices.SortFunc(known, func(a, b idHash128) int { return bytes.Compare(a[:], b[:]) })
	known = slices.Compact(known)
	packed := make([]byte, len(known)*16)
	for i, h := range known {
		copy(packed[i*16:i*16+16], h[:])
	}
	idx := &PrivacyIndex{
		Version: PrivacyIndexVersion, RelabelVersion: relabelVer, ColdGeneration: st.ColdGeneration(),
		SpaceDomainsHash: entry.SpaceDomainsFingerprint(explicit), NonWork: nonWork, Known: packed,
	}
	tierOf := func(h idHash128) (entry.PrivacyTier, bool) {
		if t, ok := tierByHash[h]; ok {
			return t, true
		}
		if idx.hasKnownHash(h) {
			return entry.PrivacyWorkOrGeneral, true
		}
		return entry.PrivacyUnset, false
	}
	for iter := 0; iter <= len(nodes); iter++ {
		changed := false
		for i := range nodes {
			if propagatePrivNode(&nodes[i], tierOf, withAudit) {
				tierByHash[nodes[i].h], changed = nodes[i].tier, true
			}
		}
		if !changed {
			break
		}
	}
	for i := range nodes {
		if n := &nodes[i]; n.tier != entry.PrivacyWorkOrGeneral && n.tier.Valid() {
			nonWork[n.id] = n.tier
		}
		if withAudit {
			audit[nodes[i].id] = PrivacyAuditInfo{Tier: nodes[i].tier, Reason: nodes[i].reason, MixedWorkLifeKept: nodes[i].mixedKpt}
		}
	}
	return idx, audit, nil
}

func propagatePrivNode(n *privNode, tierOf func(idHash128) (entry.PrivacyTier, bool), withAudit bool) bool {
	next, nextReason, mixed := n.tier, n.reason, false
	if n.hasMerged {
		if mt, ok := tierOf(n.mergedInto); !ok && next == entry.PrivacyWorkOrGeneral {
			next, nextReason = entry.PrivacyOwnerLife, "dangling_merged_into"
		} else if ok && entry.MaxPrivacyTier(next, mt) != next {
			next, nextReason = mt, "merged_into:"+string(mt)
		}
	}
	if len(n.members) > 0 && next != entry.PrivacyOwnerHealth {
		var hasWork, hasLife, hasHealth, hasUnknown bool
		for _, mh := range n.members {
			switch mt, ok := tierOf(mh); {
			case !ok:
				hasUnknown = true
			case mt == entry.PrivacyOwnerHealth:
				hasHealth = true
			case mt == entry.PrivacyOwnerLife:
				hasLife = true
			default:
				hasWork = true
			}
		}
		switch {
		case hasHealth:
			next, nextReason = entry.PrivacyOwnerHealth, "member:health"
		case hasUnknown && next == entry.PrivacyWorkOrGeneral:
			next, nextReason = entry.PrivacyOwnerLife, "dangling_member"
		case hasLife && n.workMethod && hasWork && next == entry.PrivacyWorkOrGeneral:
			mixed, nextReason = true, "work_method_mixed_work_life"
		case hasLife && next == entry.PrivacyWorkOrGeneral:
			next, nextReason = entry.PrivacyOwnerLife, "member:life"
		}
	}
	n.mixedKpt = mixed && next == entry.PrivacyWorkOrGeneral
	if next != n.tier {
		n.tier, n.reason = next, nextReason
		return true
	}
	if withAudit && n.mixedKpt {
		n.reason = nextReason
	}
	return false
}

// EnsurePrivacyIndex loads a matching persisted index or builds and saves it before serving.
func (s *Store) EnsurePrivacyIndex(explicit map[string]string) (*PrivacyIndex, error) {
	if s == nil || s.S == nil {
		return nil, nil
	}
	fp, coldGen := entry.SpaceDomainsFingerprint(explicit), s.S.ColdGeneration()
	if s.S.privacyIdx != nil && s.S.privacyIdx.Matches(s.S.DomainRelabelVersion, coldGen, fp) {
		return s.S.privacyIdx, nil
	}
	if loaded, err := LoadPrivacyIndex(s.Dir); s.Dir != "" && err == nil && loaded.Matches(s.S.DomainRelabelVersion, coldGen, fp) {
		s.S.privacyIdx = loaded
		return loaded, nil
	}
	idx, err := BuildPrivacyIndex(s.S, explicit)
	if err != nil {
		return nil, err
	}
	s.S.privacyIdx = idx
	if s.Dir != "" && !s.NoEvents {
		return idx, idx.Save(s.Dir)
	}
	return idx, nil
}
