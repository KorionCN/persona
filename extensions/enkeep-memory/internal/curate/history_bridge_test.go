package curate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/history"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/norm"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func writeBridgeKB(t *testing.T, ownerName string, chats map[string]struct {
	meta string
	days map[string]string
}) *kbsrc.Fixture {
	t.Helper()
	root := t.TempDir()
	if ownerName != "" {
		if err := os.WriteFile(filepath.Join(root, "owner.json"), []byte(`{"name":"`+ownerName+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for chatID, ch := range chats {
		dir := filepath.Join(root, "chats", chatID)
		if err := os.MkdirAll(filepath.Join(dir, "messages"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(ch.meta), 0o600); err != nil {
			t.Fatal(err)
		}
		for day, content := range ch.days {
			if err := os.WriteFile(filepath.Join(dir, "messages", day+".md"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	fx, err := kbsrc.LoadFixture(root)
	if err != nil {
		t.Fatalf("LoadFixture: %v", err)
	}
	return fx
}

// TestHistoryBridgeFactsAndLifeHealthNotDropped verifies that history extraction
// persists verified facts[] (including health/life facts without dropping them at
// ingest) alongside observations[], rejects hallucinated quotes, and keeps history
// entries Candidate with Count=0 and EraHistory.
func TestHistoryBridgeFactsAndLifeHealthNotDropped(t *testing.T) {
	fx := writeBridgeKB(t, "Alex Rivera", map[string]struct {
		meta string
		days map[string]string
	}{
		"dm-family": {
			meta: `{"source":"synth-im","kind":"dm","name":"Morgan Rivera","messages":3,"last_at":"2025-05-10T10:00:00Z"}`,
			days: map[string]string{
				"2025-05-10": "- 09:00 " + norm.Me + ": The seasonal allergy medical checkup at Maple Clinic is scheduled for 2025-05-18 at 10:00.\n" +
					"- 09:05 " + norm.Me + ": We renewed the apartment lease for Harbor Building unit 4B through 2026-05-31.\n" +
					"- 09:10 " + norm.Me + ": I always keep printed backup travel documents in the front zipper pocket.\n",
			},
		},
	})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := &Curator{Src: fx, St: st, Lang: "en"}
	bridge := NewHistoryBridge(c)

	day, err := history.NewKBSourceAdapter(fx).ReadDay(t.Context(), "dm-family", "2025-05-10")
	if err != nil {
		t.Fatal(err)
	}

	rawAnswer := "```json\n" + `{
	  "summary": [],
	  "facts": [
	    {
	      "kind": "status",
	      "claim": "The seasonal allergy medical checkup at Maple Clinic is scheduled for 2025-05-18.",
	      "about": "Maple Clinic",
	      "when": "2025-05-18",
	      "domain": "life",
	      "sensitive": "health",
	      "confidence": "high",
	      "moment": "kb_lookup",
	      "impact": "Check Maple Clinic appointment schedule before planning travel.",
	      "impact_object": "Maple Clinic",
	      "evidence": [{"n": 1, "quote": "seasonal allergy medical checkup at Maple Clinic is scheduled for 2025-05-18"}]
	    },
	    {
	      "kind": "status",
	      "claim": "Renewed the apartment lease for Harbor Building unit 4B through 2026-05-31.",
	      "about": "Harbor Building",
	      "when": "2025-05-10",
	      "domain": "life",
	      "confidence": "high",
	      "moment": "kb_lookup",
	      "impact": "Check Harbor Building unit 4B lease renewal deadline in spring.",
	      "impact_object": "Harbor Building",
	      "evidence": [{"n": 2, "quote": "renewed the apartment lease for Harbor Building unit 4B through 2026-05-31"}]
	    },
	    {
	      "kind": "status",
	      "claim": "Hallucinated claim with a fabricated quote.",
	      "about": "nobody",
	      "when": "2025-05-10",
	      "domain": "life",
	      "confidence": "high",
	      "moment": "kb_lookup",
	      "impact": "Reject fabricated quote during verification checks.",
	      "impact_object": "nobody",
	      "evidence": [{"n": 1, "quote": "this quote does not exist anywhere in the chat"}]
	    }
	  ],
	  "observations": [
	    {
	      "facet": "persona",
	      "type": "habit",
	      "text": "Always keep printed backup travel documents in the front zipper pocket.",
	      "domain": "life",
	      "kind": "trait",
	      "ctx": "real",
	      "confidence": "high",
	      "impact": {"moment": "kb_lookup", "action": "Check front zipper pocket checklist when preparing travel documents.", "object": "travel documents"},
	      "evidence": [{"n": 3, "quote": "keep printed backup travel documents in the front zipper pocket"}]
	    }
	  ]
	}` + "\n```"

	res, err := bridge.ExtractBatch(t.Context(), history.BatchExtractRequest{
		Chat:     "dm-family",
		Days:     []history.BatchDayInput{{Item: history.QueueItem{Chat: "dm-family", Day: "2025-05-10", Fingerprint: "fp1"}, Day: day}},
		Language: "en",
		NowRFC:   "2026-12-26T00:00:00Z",
		Call: func(_ context.Context, req history.ContractRequest) (string, error) {
			if !strings.Contains(req.UserJSON, `"Alex Rivera"`) || !strings.Contains(req.UserJSON, `"Morgan Rivera"`) {
				t.Errorf("contract request missing owner/chat context: %s", req.UserJSON)
			}
			return rawAnswer, nil
		},
	})
	if err != nil {
		t.Fatalf("ExtractBatch: %v", err)
	}
	if res.Facts != 2 {
		t.Fatalf("Facts kept = %d, want 2 (health + lease; hallucinated dropped)", res.Facts)
	}
	if len(res.Entries) != 3 {
		t.Fatalf("Entries = %d, want 3 (2 facts + 1 observation)", len(res.Entries))
	}

	var sawHealth, sawLease, sawObs bool
	for _, e := range res.Entries {
		if e.Status != entry.Candidate || e.Count != 0 {
			t.Errorf("entry %s has status=%q count=%d, want Candidate/0", e.ID, e.Status, e.Count)
		}
		if len(e.Evidence) == 0 || e.Evidence[0].Era != entry.EraHistory {
			t.Errorf("entry %s missing EraHistory: %+v", e.ID, e.Evidence)
		}
		if strings.Contains(e.Text, "Maple Clinic") {
			sawHealth = true
			if !slices.Contains(e.Cats(), entry.CatHealth) {
				t.Errorf("health fact missing CatHealth tag: categories=%v", e.Categories)
			}
		}
		if strings.Contains(e.Text, "Harbor Building") {
			sawLease = true
		}
		if strings.Contains(e.Text, "zipper pocket") {
			sawObs = true
		}
	}
	if !sawHealth || !sawLease || !sawObs {
		t.Fatalf("expected health=%v lease=%v obs=%v", sawHealth, sawLease, sawObs)
	}

	// Zero-model replay produces the exact same entries.
	replayed, err := bridge.ReplayBatch(t.Context(), history.BatchReplayRequest{
		Chat:     "dm-family",
		Days:     []history.BatchDayInput{{Item: history.QueueItem{Chat: "dm-family", Day: "2025-05-10", Fingerprint: "fp1"}, Day: day}},
		Parts:    res.Parts,
		Language: "en",
		NowRFC:   "2026-12-26T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("ReplayBatch: %v", err)
	}
	if len(replayed.Entries) != len(res.Entries) || replayed.Facts != res.Facts {
		t.Fatalf("replay diverged: entries=%d/%d facts=%d/%d", len(replayed.Entries), len(res.Entries), replayed.Facts, res.Facts)
	}
}

// TestHistoryBridgeGroupStrangerNotAttributedToOwner verifies that in a group chat,
// speaker attribution populates owner_names/chat_name/kind and rejects observations
// citing a stranger's line as self-attributed user memory, while keeping owner lines.
func TestHistoryBridgeGroupStrangerNotAttributedToOwner(t *testing.T) {
	fx := writeBridgeKB(t, "Alex Rivera", map[string]struct {
		meta string
		days map[string]string
	}{
		"grp-community": {
			meta: `{"source":"synth-im","kind":"group","name":"Neighborhood Cycling Club","messages":2,"last_at":"2025-06-01T11:00:00Z"}`,
			days: map[string]string{
				"2025-06-01": "- 10:00 Jordan Lee: I commute by folding bicycle every weekday and prefer steel frames over carbon.\n" +
					"- 10:05 " + norm.Me + ": I ride the north river loop on Sunday mornings whenever the trail is dry.\n",
			},
		},
	})
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := &Curator{Src: fx, St: st, Lang: "en"}
	bridge := NewHistoryBridge(c)
	day, err := history.NewKBSourceAdapter(fx).ReadDay(t.Context(), "grp-community", "2025-06-01")
	if err != nil {
		t.Fatal(err)
	}

	rawAnswer := `{
	  "summary": [],
	  "facts": [],
	  "observations": [
	    {
	      "facet": "persona",
	      "type": "habit",
	      "text": "Commute by folding bicycle every weekday and prefer steel frames.",
	      "domain": "life",
	      "kind": "trait",
	      "ctx": "real",
	      "confidence": "high",
	      "impact": {"moment": "kb_lookup", "action": "Suggest folding bicycle commuter gear when asked about weekday rides.", "object": "bicycle"},
	      "evidence": [{"n": 1, "quote": "commute by folding bicycle every weekday and prefer steel frames"}]
	    },
	    {
	      "facet": "persona",
	      "type": "habit",
	      "text": "Ride the north river loop on Sunday mornings whenever the trail is dry.",
	      "domain": "life",
	      "kind": "trait",
	      "ctx": "real",
	      "confidence": "high",
	      "impact": {"moment": "kb_lookup", "action": "Check Sunday trail weather before suggesting north river loop plans.", "object": "north river loop"},
	      "evidence": [{"n": 2, "quote": "ride the north river loop on Sunday mornings whenever the trail is dry"}]
	    }
	  ]
	}`

	var seenUserJSON string
	res, err := bridge.ExtractBatch(t.Context(), history.BatchExtractRequest{
		Chat:     "grp-community",
		Days:     []history.BatchDayInput{{Item: history.QueueItem{Chat: "grp-community", Day: "2025-06-01", Fingerprint: "fp-grp"}, Day: day}},
		Language: "en",
		NowRFC:   "2026-12-26T00:00:00Z",
		Call: func(_ context.Context, req history.ContractRequest) (string, error) {
			seenUserJSON = req.UserJSON
			return rawAnswer, nil
		},
	})
	if err != nil {
		t.Fatalf("ExtractBatch: %v", err)
	}
	var wireIn struct {
		Kind       string   `json:"kind"`
		ChatName   string   `json:"chat_name"`
		OwnerNames []string `json:"owner_names"`
	}
	if err := json.Unmarshal([]byte(seenUserJSON), &wireIn); err != nil {
		t.Fatalf("unmarshal UserJSON: %v", err)
	}
	if wireIn.Kind != "group" || wireIn.ChatName != "Neighborhood Cycling Club" || len(wireIn.OwnerNames) == 0 || wireIn.OwnerNames[0] != "Alex Rivera" {
		t.Fatalf("missing group speaker/chat context: %+v", wireIn)
	}
	if len(res.Entries) != 1 {
		t.Fatalf("entries = %d, want 1 (stranger persona must be rejected, owner kept): %+v", len(res.Entries), res.Entries)
	}
	if !strings.Contains(res.Entries[0].Text, "north river loop") {
		t.Fatalf("wrong entry kept: %q", res.Entries[0].Text)
	}
	if res.Entries[0].Evidence[0].Who != entry.WhoSelf {
		t.Fatalf("owner evidence Who = %q, want %q", res.Entries[0].Evidence[0].Who, entry.WhoSelf)
	}
}

// TestHistoryBridgeSingleDayVsMergedDayEquivalenceAndCrossReplay verifies that:
//  1. Composite line numbers NEVER leak into persisted DB evidence (original Day & OrigN are preserved).
//  2. Running the same two days as two single-day extractions vs one merged multi-day
//     extraction produces identical entry IDs, evidence days, and original line numbers.
//  3. Cross-replaying merged entries into the single-day store (and vice versa) via
//     Curator.Observe adds zero duplicate entries and zero duplicate evidence rows.
func TestHistoryBridgeSingleDayVsMergedDayEquivalenceAndCrossReplay(t *testing.T) {
	fx := writeBridgeKB(t, "Alex Rivera", map[string]struct {
		meta string
		days map[string]string
	}{
		"dm-work": {
			meta: `{"source":"synth-im","kind":"dm","name":"Taylor Kim","messages":4,"last_at":"2025-04-02T10:00:00Z"}`,
			days: map[string]string{
				"2025-04-01": "- 09:00 " + norm.Me + ": The cedar greenhouse roof inspection passed on 2025-04-01 with zero leaks found.\n" +
					"- 09:05 Taylor Kim: Great news, I logged the inspection certificate.\n",
				"2025-04-02": "- 08:30 Taylor Kim: Did the pump replacement arrive today?\n" +
					"- 08:45 " + norm.Me + ": Yes, the solar irrigation pump installation completed on 2025-04-02 for bed 3.\n",
			},
		},
	})
	kb := history.NewKBSourceAdapter(fx)
	day1, err := kb.ReadDay(t.Context(), "dm-work", "2025-04-01")
	if err != nil {
		t.Fatal(err)
	}
	day2, err := kb.ReadDay(t.Context(), "dm-work", "2025-04-02")
	if err != nil {
		t.Fatal(err)
	}

	singleAns1 := `{
	  "summary": [],
	  "facts": [{
	    "kind": "status",
	    "claim": "The cedar greenhouse roof inspection passed on 2025-04-01 with zero leaks.",
	    "about": "cedar greenhouse",
	    "when": "2025-04-01",
	    "domain": "life",
	    "confidence": "high",
	    "moment": "kb_lookup",
	    "impact": "Skip roof leak repair scheduling for cedar greenhouse this season.",
	    "impact_object": "cedar greenhouse",
	    "evidence": [{"n": 1, "quote": "The cedar greenhouse roof inspection passed on 2025-04-01 with zero leaks"}]
	  }],
	  "observations": []
	}`
	singleAns2 := `{
	  "summary": [],
	  "facts": [{
	    "kind": "status",
	    "claim": "The solar irrigation pump installation completed on 2025-04-02 for bed 3.",
	    "about": "bed 3",
	    "when": "2025-04-02",
	    "domain": "life",
	    "confidence": "high",
	    "moment": "kb_lookup",
	    "impact": "Route bed 3 watering maintenance through solar irrigation pump checks.",
	    "impact_object": "bed 3",
	    "evidence": [{"n": 2, "quote": "the solar irrigation pump installation completed on 2025-04-02 for bed 3"}]
	  }],
	  "observations": []
	}`
	// In merged mode, day1 has composite lines 1..2 and day2 has composite lines 3..4,
	// so day2's original line 2 is composite line 4.
	mergedAns := `{
	  "summary": [],
	  "facts": [
	    {
	      "kind": "status",
	      "claim": "The cedar greenhouse roof inspection passed on 2025-04-01 with zero leaks.",
	      "about": "cedar greenhouse",
	      "when": "2025-04-01",
	      "domain": "life",
	      "confidence": "high",
	      "moment": "kb_lookup",
	      "impact": "Skip roof leak repair scheduling for cedar greenhouse this season.",
	      "impact_object": "cedar greenhouse",
	      "evidence": [{"n": 1, "quote": "The cedar greenhouse roof inspection passed on 2025-04-01 with zero leaks"}]
	    },
	    {
	      "kind": "status",
	      "claim": "The solar irrigation pump installation completed on 2025-04-02 for bed 3.",
	      "about": "bed 3",
	      "when": "2025-04-02",
	      "domain": "life",
	      "confidence": "high",
	      "moment": "kb_lookup",
	      "impact": "Route bed 3 watering maintenance through solar irrigation pump checks.",
	      "impact_object": "bed 3",
	      "evidence": [{"n": 4, "quote": "the solar irrigation pump installation completed on 2025-04-02 for bed 3"}]
	    }
	  ],
	  "observations": []
	}`

	stSingle, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cSingle := &Curator{Src: fx, St: stSingle, Lang: "en"}
	bSingle := NewHistoryBridge(cSingle)

	r1, err := bSingle.ExtractBatch(t.Context(), history.BatchExtractRequest{
		Chat: "dm-work", Language: "en", NowRFC: "2026-12-26T00:00:00Z",
		Days: []history.BatchDayInput{{Item: history.QueueItem{Chat: "dm-work", Day: "2025-04-01", Fingerprint: "fp1"}, Day: day1}},
		Call: func(context.Context, history.ContractRequest) (string, error) { return singleAns1, nil },
	})
	if err != nil {
		t.Fatalf("single day1: %v", err)
	}
	r2, err := bSingle.ExtractBatch(t.Context(), history.BatchExtractRequest{
		Chat: "dm-work", Language: "en", NowRFC: "2026-12-26T00:00:00Z",
		Days: []history.BatchDayInput{{Item: history.QueueItem{Chat: "dm-work", Day: "2025-04-02", Fingerprint: "fp2"}, Day: day2}},
		Call: func(context.Context, history.ContractRequest) (string, error) { return singleAns2, nil },
	})
	if err != nil {
		t.Fatalf("single day2: %v", err)
	}
	stSingle.Lock()
	for _, e := range append(r1.Entries, r2.Entries...) {
		cSingle.Observe(e, "hist-single")
	}
	stSingle.Unlock()

	stMerged, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cMerged := &Curator{Src: fx, St: stMerged, Lang: "en"}
	bMerged := NewHistoryBridge(cMerged)

	rMerged, err := bMerged.ExtractBatch(t.Context(), history.BatchExtractRequest{
		Chat: "dm-work", Language: "en", NowRFC: "2026-12-26T00:00:00Z",
		Days: []history.BatchDayInput{
			{Item: history.QueueItem{Chat: "dm-work", Day: "2025-04-01", Fingerprint: "fp1"}, Day: day1},
			{Item: history.QueueItem{Chat: "dm-work", Day: "2025-04-02", Fingerprint: "fp2"}, Day: day2},
		},
		Call: func(context.Context, history.ContractRequest) (string, error) { return mergedAns, nil },
	})
	if err != nil {
		t.Fatalf("merged batch: %v", err)
	}
	if len(rMerged.Entries) != 2 {
		t.Fatalf("merged entries = %d, want 2", len(rMerged.Entries))
	}
	stMerged.Lock()
	for _, e := range rMerged.Entries {
		cMerged.Observe(e, "hist-merged")
	}
	stMerged.Unlock()

	// 1. Compare single-day store vs merged-day store: identical IDs, Day, and OrigN (never composite 4!).
	if len(stSingle.S.Entries) != 2 || len(stMerged.S.Entries) != 2 {
		t.Fatalf("store counts single=%d merged=%d, want 2/2", len(stSingle.S.Entries), len(stMerged.S.Entries))
	}
	type evKey struct {
		Day string
		N   int
		Era string
	}
	evKeys := func(e *entry.Entry) []evKey {
		out := make([]evKey, len(e.Evidence))
		for i, ev := range e.Evidence {
			out[i] = evKey{Day: ev.Day, N: ev.N, Era: ev.Era}
		}
		return out
	}
	for id, es := range stSingle.S.Entries {
		em, ok := stMerged.S.Entries[id]
		if !ok {
			t.Fatalf("merged store missing entry ID %s from single-day run", id)
		}
		ks, km := evKeys(es), evKeys(em)
		if !reflect.DeepEqual(ks, km) {
			t.Fatalf("entry %s evidence mismatch single=%+v merged=%+v", id, ks, km)
		}
		for _, k := range km {
			if k.Day == "2025-04-02" && k.N != 2 {
				t.Fatalf("day2 evidence leaked composite line number N=%d, want original N=2", k.N)
			}
		}
	}

	// 2. Cross-replay merged entries into single-day store -> zero duplicate entries or evidence rows.
	stSingle.Lock()
	for _, e := range rMerged.Entries {
		cSingle.Observe(e, "hist-cross")
	}
	stSingle.Unlock()
	if len(stSingle.S.Entries) != 2 {
		t.Fatalf("cross-replay created duplicate entries: %d", len(stSingle.S.Entries))
	}
	for id, e := range stSingle.S.Entries {
		if len(e.Evidence) != 1 {
			t.Fatalf("cross-replay duplicated evidence on %s: %+v", id, e.Evidence)
		}
		if e.Count != 0 || e.Status != entry.Candidate {
			t.Fatalf("cross-replay altered count/status on %s: count=%d status=%s", id, e.Count, e.Status)
		}
	}
}

// TestHistoryObserveProtectsLiveDeletedAndUserEdited verifies all history safety
// invariants inside Curator.Observe: never bump Count or overwrite newer Last on a
// live entry, and never resurrect deleted, wrong-verdict, or user-edited entries.
func TestHistoryObserveProtectsLiveDeletedAndUserEdited(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := &Curator{St: st, Lang: "en"}

	makeHist := func(text string) *entry.Entry {
		e := &entry.Entry{
			Facet:  entry.World,
			Grain:  entry.Action,
			Kind:   entry.KindState,
			Text:   text,
			Status: entry.Candidate,
			Origin: entry.Behavior,
			Evidence: []entry.Evidence{{
				Source: entry.SrcChat, Ref: "chats/dm-old", Day: "2024-03-01", N: 1,
				Quote: text, Who: entry.WhoSelf, Role: "user", Era: entry.EraHistory,
			}},
		}
		stampHistoryEntry(e, "daily/21", "2024-03-01", "2026-12-26T00:00:00Z")
		return e
	}

	// 1. Existing live entry: history merge adds evidence without bumping Count or changing Last.
	liveText := "Prefers reviewing schematics before ordering parts."
	liveID := EntryID(entry.World, entry.Action, liveText, "")
	st.S.Entries[liveID] = &entry.Entry{
		ID: liveID, Facet: entry.World, Grain: entry.Action, Kind: entry.KindState,
		Text: liveText, Status: entry.Stable, Origin: entry.Behavior,
		Count: 2, First: "2026-01-10", Last: "2026-06-15",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/dm-live", Day: "2026-06-15", N: 1, Who: entry.WhoSelf, Role: "user"}},
	}

	// 2. Deleted entry: history observe must NOT resurrect.
	delText := "Deleted historical note that must stay deleted."
	delID := EntryID(entry.World, entry.Action, delText, "")
	st.S.Entries[delID] = &entry.Entry{
		ID: delID, Facet: entry.World, Grain: entry.Action, Text: delText,
		Status: entry.Candidate, Deleted: true, First: "2025-01-01", Last: "2025-01-01",
	}

	// 3. Retired/wrong-verdict entry: history observe must NOT resurrect.
	retText := "Retired historical note marked wrong by user."
	retID := EntryID(entry.World, entry.Action, retText, "")
	st.S.Entries[retID] = &entry.Entry{
		ID: retID, Facet: entry.World, Grain: entry.Action, Text: retText,
		Status: entry.Retired, First: "2025-01-01", Last: "2025-01-01",
	}

	// 4. User-edited entry: history observe must NOT overwrite or append to user edits.
	editText := "User-edited note with custom wording."
	editID := EntryID(entry.World, entry.Action, editText, "")
	st.S.Entries[editID] = &entry.Entry{
		ID: editID, Facet: entry.World, Grain: entry.Action, Text: editText,
		Status: entry.Stable, Count: 1, First: "2025-02-01", Last: "2026-02-01",
		User:     &entry.UserEdit{Text: "User customized text"},
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/dm-edit", Day: "2026-02-01", N: 1, Who: entry.WhoSelf, Role: "user"}},
	}

	st.Lock()
	gotLive := c.Observe(makeHist(liveText), "hist")
	gotDel := c.Observe(makeHist(delText), "hist")
	gotRet := c.Observe(makeHist(retText), "hist")
	gotEdit := c.Observe(makeHist(editText), "hist")
	st.Unlock()

	if gotLive != liveID {
		t.Fatalf("live merge returned %q, want %q", gotLive, liveID)
	}
	if st.S.Entries[liveID].Count != 2 || st.S.Entries[liveID].Last != "2026-06-15" || st.S.Entries[liveID].First != "2024-03-01" {
		t.Fatalf("live entry corrupted by history merge: count=%d first=%s last=%s",
			st.S.Entries[liveID].Count, st.S.Entries[liveID].First, st.S.Entries[liveID].Last)
	}
	if len(st.S.Entries[liveID].Evidence) != 2 {
		t.Fatalf("live entry should keep live + history evidence, got %d", len(st.S.Entries[liveID].Evidence))
	}
	if gotDel != "" || !st.S.Entries[delID].Deleted {
		t.Fatalf("deleted entry was resurrected: id=%q deleted=%v", gotDel, st.S.Entries[delID].Deleted)
	}
	if gotRet != "" || st.S.Entries[retID].Status != entry.Retired {
		t.Fatalf("retired entry was resurrected: id=%q status=%s", gotRet, st.S.Entries[retID].Status)
	}
	if gotEdit != "" || len(st.S.Entries[editID].Evidence) != 1 || st.S.Entries[editID].User.Text != "User customized text" {
		t.Fatalf("user-edited entry was mutated: id=%q ev=%d user=%+v", gotEdit, len(st.S.Entries[editID].Evidence), st.S.Entries[editID].User)
	}
}

// TestHistoryObserveGuardsExpiredRetiredColdTierAndOverlapTwin covers:
//   - M3: expired-retired entry (Status=Retired + ValidTo) is NOT resurrected or modified.
//   - M4: cold-tier expired-retired and user-owned (User.Text, Pinned, SelfReport) entries
//     are NOT modified or promoted into hot state.
//   - M9: overlapTwin matching a user-owned (hot or cold) or retired entry is blocked.
//   - History merge does NOT pollute ObservedUserWeeks / ObservedSceneTypes.
//   - New all-history entries unconditionally initialize Claims.
//   - trimEvidence evicts oldest EraHistory rows first before newer daily evidence.
func TestHistoryObserveGuardsExpiredRetiredColdTierAndOverlapTwin(t *testing.T) {
	t.Setenv("ENKEEP_COLD_TIER", "on")
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := &Curator{St: st, Lang: "en"}

	makeHist := func(facet entry.Facet, text, ref, day string, n int) *entry.Entry {
		e := &entry.Entry{
			Facet:  facet,
			Grain:  entry.Action,
			Kind:   entry.KindState,
			Text:   text,
			Status: entry.Candidate,
			Origin: entry.Behavior,
			Evidence: []entry.Evidence{{
				Source: entry.SrcChat, Ref: ref, Day: day, N: n,
				Quote: text, Who: entry.WhoSelf, Role: "user", Era: entry.EraHistory,
			}},
		}
		stampHistoryEntry(e, "daily/21", day, "2026-12-26T00:00:00Z")
		return e
	}

	// M3: hot expired-retired entry (ValidTo set so isExpiredRetired == true).
	expHotText := "Used legacy irrigation manifold before spring retrofit."
	expHotID := EntryID(entry.World, entry.Action, expHotText, "")
	expHot := &entry.Entry{
		ID: expHotID, Facet: entry.World, Grain: entry.Action, Text: expHotText,
		Status: entry.Retired, ValidFrom: "2024-01-01", ValidTo: "2025-03-01",
		First: "2024-01-01", Last: "2025-03-01",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/dm-live", Day: "2024-01-01", N: 1, Who: entry.WhoSelf, Role: "user"}},
	}

	// M4: cold-tier expired-retired entry (Retier moves old Retired entries to cold).
	expColdText := "Cold expired retired irrigation manifold note."
	expColdID := EntryID(entry.World, entry.Action, expColdText, "")
	expCold := &entry.Entry{
		ID: expColdID, Facet: entry.World, Grain: entry.Action, Text: expColdText,
		Status: entry.Retired, ValidFrom: "2024-01-01", ValidTo: "2024-06-01",
		First: "2024-01-01", Last: "2024-06-01",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/dm-cold-1", Day: "2024-01-01", N: 1, Who: entry.WhoSelf, Role: "user"}},
	}

	// M9: hot user-owned entry (Pinned / SelfReport) that matches via overlapTwin
	// (slightly different text with Jaccard >= 0.6 citing the same ref/day/n).
	twinOwnedText := "Always inspect greenhouse roof latch before autumn storms arrive."
	twinOwnedID := EntryID(entry.Workflow, entry.Action, twinOwnedText, "")
	twinOwned := &entry.Entry{
		ID: twinOwnedID, Facet: entry.Workflow, Grain: entry.Action, Text: twinOwnedText,
		Status: entry.Stable, Origin: entry.SelfReport, Pinned: true,
		Count: 1, First: "2024-04-01", Last: "2026-11-30",
		Evidence: []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/dm-twin", Day: "2024-04-01", N: 5, Quote: twinOwnedText, Who: entry.WhoSelf, Role: "user"}},
	}

	// Live entry to check provenance isolation (history merge must NOT pollute ObservedUserWeeks/ObservedSceneTypes).
	provText := "Reviews greenhouse telemetry logs every morning before watering."
	provID := EntryID(entry.Workflow, entry.Action, provText, "")
	provLive := &entry.Entry{
		ID: provID, Facet: entry.Workflow, Grain: entry.Action, Text: provText,
		Status: entry.Stable, Origin: entry.Behavior, Count: 1,
		First: "2026-11-20", Last: "2026-11-30",
		ObservedUserWeeks:  []string{"2026-W48"},
		ObservedSceneTypes: []string{"dm"},
		Evidence:           []entry.Evidence{{Source: entry.SrcChat, Ref: "chats/dm-prov", Day: "2026-11-30", N: 1, Who: entry.WhoSelf, Role: "user"}},
	}

	st.Lock()
	st.S.ActiveDays = []string{"2024-01-01", "2026-12-02"}
	for _, e := range []*entry.Entry{expCold, twinOwned, provLive} {
		st.S.Entries[e.ID] = e
	}
	if err := st.Save(); err != nil {
		st.Unlock()
		t.Fatal(err)
	}
	if err := st.Retier("2026-12-02"); err != nil {
		st.Unlock()
		t.Fatal(err)
	}
	// Put M3 entry directly in hot map after retier so we test BOTH hot (M3) and cold (M4).
	st.S.Entries[expHotID] = expHot
	if !st.HasColdTier() || st.ColdLoaded() {
		st.Unlock()
		t.Fatalf("expected unloaded cold tier, got has=%v loaded=%v", st.HasColdTier(), st.ColdLoaded())
	}
	if st.S.Entries[expColdID] != nil {
		st.Unlock()
		t.Fatalf("expected expCold evicted from hot map into cold tier")
	}

	// 1. M3: hot expired-retired blocked (no resurrection, no evidence added).
	if got := c.Observe(makeHist(entry.World, expHotText, "chats/dm-old", "2024-01-05", 1), "hist-m3"); got != "" {
		st.Unlock()
		t.Fatalf("M3: hot expired-retired entry returned %q, want empty", got)
	}
	if st.S.Entries[expHotID].Status != entry.Retired || len(st.S.Entries[expHotID].Evidence) != 1 {
		st.Unlock()
		t.Fatalf("M3: hot expired-retired entry was mutated: status=%s ev=%d", st.S.Entries[expHotID].Status, len(st.S.Entries[expHotID].Evidence))
	}

	// 2. M4: cold expired-retired blocked without promoting into hot map.
	if got := c.Observe(makeHist(entry.World, expColdText, "chats/dm-old", "2024-01-06", 1), "hist-m4-ret"); got != "" {
		st.Unlock()
		t.Fatalf("M4: cold expired-retired returned %q, want empty", got)
	}
	if st.S.Entries[expColdID] != nil {
		st.Unlock()
		t.Fatalf("M4: cold expired-retired was promoted into hot map")
	}

	// 3. M9: overlapTwin with slightly different text on same (ref, day, n) targeting pinned/self-report entry is blocked.
	twinHist := makeHist(entry.Workflow, "Always inspect greenhouse roof latch before autumn storms begin.", "chats/dm-twin", "2024-04-01", 5)
	if twinHist.ID == twinOwnedID {
		st.Unlock()
		t.Fatal("test setup: twinHist must have distinct EntryID so it exercises overlapTwin")
	}
	if got := c.Observe(twinHist, "hist-m9"); got != "" {
		st.Unlock()
		t.Fatalf("M9: overlapTwin on user-owned entry returned %q, want empty", got)
	}
	if len(st.S.Entries[twinOwnedID].Evidence) != 1 || st.S.Entries[twinHist.ID] != nil {
		st.Unlock()
		t.Fatalf("M9: overlapTwin mutated owned entry (ev=%d) or inserted duplicate (%v)", len(st.S.Entries[twinOwnedID].Evidence), st.S.Entries[twinHist.ID] != nil)
	}

	// 4. Provenance isolation: history merge into live entry does NOT add weeks or scenes.
	provHist := makeHist(entry.Workflow, provText, "chats/grp-hist", "2024-05-01", 2)
	provHist.ObservedUserWeeks = []string{"2024-W18"}
	provHist.ObservedSceneTypes = []string{"group"}
	if got := c.Observe(provHist, "hist-prov"); got != provID {
		st.Unlock()
		t.Fatalf("live provenance merge returned %q, want %q", got, provID)
	}
	if !reflect.DeepEqual(st.S.Entries[provID].ObservedUserWeeks, []string{"2026-W48"}) ||
		!reflect.DeepEqual(st.S.Entries[provID].ObservedSceneTypes, []string{"dm"}) {
		st.Unlock()
		t.Fatalf("history merge polluted provenance: weeks=%v scenes=%v",
			st.S.Entries[provID].ObservedUserWeeks, st.S.Entries[provID].ObservedSceneTypes)
	}

	// 5. Unconditional Claims initialization on brand-new all-history entry.
	freshHist := makeHist(entry.Workflow, "Checks cold frame vents every Tuesday morning.", "chats/dm-fresh", "2024-07-02", 1)
	freshID := c.Observe(freshHist, "hist-claims")
	if freshID == "" || st.S.Entries[freshID] == nil || st.S.Entries[freshID].Claims == nil {
		st.Unlock()
		t.Fatalf("new all-history entry must initialize Claims unconditionally: id=%q entry=%+v", freshID, st.S.Entries[freshID])
	}
	st.Unlock()

	// 6. trimEvidence drops oldest EraHistory rows before newer daily rows.
	var mixed []entry.Evidence
	for i := 1; i <= 50; i++ {
		mixed = append(mixed, entry.Evidence{
			Source: entry.SrcChat, Ref: "chats/dm-daily", Day: "2026-11-01", N: i, Era: "",
		})
	}
	for i := 1; i <= 20; i++ {
		mixed = append(mixed, entry.Evidence{
			Source: entry.SrcChat, Ref: "chats/dm-hist", Day: "2024-01-" + fmt.Sprintf("%02d", i), N: i, Era: entry.EraHistory,
		})
	}
	trimmed := trimEvidence(mixed)
	if len(trimmed) != maxEvidence {
		t.Fatalf("trimEvidence len = %d, want %d", len(trimmed), maxEvidence)
	}
	dailyKept, histKept := 0, 0
	for _, ev := range trimmed {
		if ev.Era == entry.EraHistory {
			histKept++
			if ev.Day <= "2024-01-10" {
				t.Fatalf("trimEvidence failed to drop oldest history row first: kept %+v", ev)
			}
		} else {
			dailyKept++
		}
	}
	if dailyKept != 50 || histKept != 10 {
		t.Fatalf("trimEvidence kept daily=%d hist=%d, want 50/10", dailyKept, histKept)
	}
}

// TestHistoryBridgeGroupSameNameStrangerNotOwnerAndDomainTwinParity verifies:
//   - A group message whose speaker matches the owner's display name ("Alex Rivera")
//     or literal "me" stays TierBackground and produces zero facts/observations.
//   - Work+life split observations citing the exact same (day, ref, quote) unify
//     domain and collapse into one entry through the shared daily helpers.
func TestHistoryBridgeGroupSameNameStrangerNotOwnerAndDomainTwinParity(t *testing.T) {
	kbDir := t.TempDir()
	writeFile := func(rel, body string) {
		t.Helper()
		p := filepath.Join(kbDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("owner.json", `{"name":"Alex Rivera"}`)
	writeFile("chats/grp-stranger/meta.json", `{"source":"openwechat","kind":"group","name":"Town Gardeners","messages":2}`)
	writeFile("chats/dm-parity/meta.json", `{"source":"openwechat","kind":"dm","name":"Morgan Lin","messages":1}`)

	fx, err := kbsrc.LoadFixture(kbDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := &Curator{Src: fx, St: st, Lang: "en"}
	bridge := NewHistoryBridge(c)

	// 1. Group with same-name stranger ("Alex Rivera") and literal "me" -> TierBackground (no facts or self obs).
	strangerDay := history.KBDay{
		Day: "2025-04-01",
		Messages: []history.KBMessage{
			{N: 1, Text: "09:00 Alex Rivera: I always start my morning with pour-over coffee before watering."},
			{N: 2, Text: "09:05 me: The north gate lock was replaced with a brass padlock on 2025-04-01."},
		},
	}
	strangerAns := `{
	  "summary": [],
	  "facts": [{
	    "kind": "status",
	    "claim": "The north gate lock was replaced with a brass padlock on 2025-04-01.",
	    "about": "north gate lock",
	    "when": "2025-04-01",
	    "domain": "life",
	    "confidence": "high",
	    "moment": "kb_lookup",
	    "impact": "Use brass padlock key for north gate access.",
	    "impact_object": "north gate lock",
	    "evidence": [{"n": 2, "quote": "The north gate lock was replaced with a brass padlock on 2025-04-01"}]
	  }],
	  "observations": [{
	    "facet": "persona",
	    "type": "habit",
	    "text": "Starts every morning with pour-over coffee before watering.",
	    "domain": "life",
	    "kind": "trait",
	    "ctx": "real",
	    "confidence": "high",
	    "impact": {"moment": "kb_lookup", "action": "Assume morning pour-over coffee routine.", "object": "coffee"},
	    "evidence": [{"n": 1, "quote": "always start my morning with pour-over coffee before watering"}]
	  }]
	}`
	resStranger, err := bridge.ExtractBatch(t.Context(), history.BatchExtractRequest{
		Chat: "grp-stranger", Language: "en", NowRFC: "2026-12-26T00:00:00Z",
		Days: []history.BatchDayInput{{Item: history.QueueItem{Chat: "grp-stranger", Day: "2025-04-01", Fingerprint: "fp-s"}, Day: strangerDay}},
		Call: func(context.Context, history.ContractRequest) (string, error) { return strangerAns, nil },
	})
	if err != nil {
		t.Fatalf("stranger group ExtractBatch: %v", err)
	}
	if len(resStranger.Entries) != 0 || resStranger.Facts != 0 {
		t.Fatalf("same-name stranger group must stay TierBackground with 0 entries/facts, got entries=%d facts=%d", len(resStranger.Entries), resStranger.Facts)
	}

	// 2. Work+life split observations citing the exact same (day, ref, quote) unify domain & dedup via daily helpers.
	parityDay := history.KBDay{
		Day: "2025-04-02",
		Messages: []history.KBMessage{
			{N: 1, Text: "09:00 " + norm.Me + ": I always run automated checks before tagging any build release."},
		},
	}
	parityAns := `{
	  "summary": [],
	  "facts": [],
	  "observations": [
	    {
	      "facet": "workflow",
	      "type": "rule",
	      "text": "Always run automated checks before tagging any build release.",
	      "choice": "run automated checks before tagging",
	      "domain": "work",
	      "kind": "rule",
	      "ctx": "real",
	      "confidence": "high",
	      "impact": {"moment": "kb_lookup", "action": "Run automated checks before tagging.", "object": "build release"},
	      "evidence": [{"n": 1, "quote": "always run automated checks before tagging any build release"}]
	    },
	    {
	      "facet": "workflow",
	      "type": "rule",
	      "text": "Always run automated checks before tagging any build release.",
	      "choice": "run automated checks before tagging",
	      "domain": "life",
	      "kind": "rule",
	      "ctx": "real",
	      "confidence": "high",
	      "impact": {"moment": "kb_lookup", "action": "Run automated checks before tagging.", "object": "build release"},
	      "evidence": [{"n": 1, "quote": "always run automated checks before tagging any build release"}]
	    }
	  ]
	}`
	resParity, err := bridge.ExtractBatch(t.Context(), history.BatchExtractRequest{
		Chat: "dm-parity", Language: "en", NowRFC: "2026-12-26T00:00:00Z",
		Days: []history.BatchDayInput{{Item: history.QueueItem{Chat: "dm-parity", Day: "2025-04-02", Fingerprint: "fp-p"}, Day: parityDay}},
		Call: func(context.Context, history.ContractRequest) (string, error) { return parityAns, nil },
	})
	if err != nil {
		t.Fatalf("parity ExtractBatch: %v", err)
	}
	if len(resParity.Entries) != 1 {
		t.Fatalf("work+life split twins on same quote must collapse to 1 entry, got %d", len(resParity.Entries))
	}
}

// TestHistoryBridgeSingleDayPartialSplitRecordsSkippedRanges verifies that when
// a single day hits a refusal on one half of its lines during bounded SplitOn,
// the surviving half is extracted with a #p=-compatible Part name and the
// skipped half is recorded in SkippedRanges with its original KB line range.
func TestHistoryBridgeSingleDayPartialSplitRecordsSkippedRanges(t *testing.T) {
	kbDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(kbDir, "chats", "dm-split"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kbDir, "owner.json"), []byte(`{"name":"Alex Rivera"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kbDir, "chats", "dm-split", "meta.json"), []byte(`{"source":"openwechat","kind":"dm","name":"Morgan Lin","messages":6}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fx, err := kbsrc.LoadFixture(kbDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bridge := NewHistoryBridge(&Curator{Src: fx, St: st, Lang: "en"})

	// Build 10 lines (original line numbers 10..19) so SplitOn (MinBatch=4, MaxDepth=2)
	// splits into [10..14] (clean, extracted) and [15..19] (poisoned with unreadable output -> skipped).
	day := history.KBDay{
		Day: "2025-04-06",
		Messages: []history.KBMessage{
			{N: 10, Text: "09:00 " + norm.Me + ": The cedar cistern filter cartridge was replaced on 2025-04-06."},
			{N: 11, Text: "09:05 Morgan Lin: Great, noted for spring maintenance."},
			{N: 12, Text: "09:10 " + norm.Me + ": Also verified bed 2 drip pressure gauge."},
			{N: 13, Text: "09:15 Morgan Lin: Sounds good."},
			{N: 14, Text: "09:20 " + norm.Me + ": Morning watering timer checked."},
			{N: 15, Text: "09:25 Morgan Lin: Checking afternoon humidity."},
			{N: 16, Text: "09:30 " + norm.Me + ": Greenhouse louvers opened."},
			{N: 17, Text: "09:35 Morgan Lin: Temperature stable."},
			{N: 18, Text: "09:40 " + norm.Me + ": UNREADABLE-THIS-LINE synthetic trigger."},
			{N: 19, Text: "09:45 Morgan Lin: Wrapping up morning inspection."},
		},
	}
	cleanAns := `{
	  "summary": [],
	  "facts": [{
	    "kind": "status",
	    "claim": "The cedar cistern filter cartridge was replaced on 2025-04-06.",
	    "about": "cedar cistern",
	    "when": "2025-04-06",
	    "domain": "life",
	    "confidence": "high",
	    "moment": "kb_lookup",
	    "impact": "Skip replacing cedar cistern filter cartridge until autumn.",
	    "impact_object": "cedar cistern",
	    "evidence": [{"n": 1, "quote": "The cedar cistern filter cartridge was replaced on 2025-04-06"}]
	  }],
	  "observations": []
	}`
	res, err := bridge.ExtractBatch(t.Context(), history.BatchExtractRequest{
		Chat: "dm-split", Language: "en", NowRFC: "2026-12-26T00:00:00Z",
		MaxLineSplitDepth: 2,
		Days:              []history.BatchDayInput{{Item: history.QueueItem{Chat: "dm-split", Day: "2025-04-06", Fingerprint: "fp-split"}, Day: day}},
		Call: func(_ context.Context, creq history.ContractRequest) (string, error) {
			if strings.Contains(creq.UserJSON, "UNREADABLE-THIS-LINE") {
				return "", &model.UnreadableOutputError{Message: "synthetic unreadable"}
			}
			if strings.Contains(creq.UserJSON, "cedar cistern filter cartridge") {
				return cleanAns, nil
			}
			return `{"summary":[],"facts":[],"observations":[]}`, nil
		},
	})
	if err != nil {
		t.Fatalf("ExtractBatch: %v", err)
	}
	if len(res.Parts) == 0 || len(res.Entries) != 1 {
		t.Fatalf("expected surviving chunk + 1 fact, got parts=%d entries=%d", len(res.Parts), len(res.Entries))
	}
	if len(res.SkippedRanges) == 0 {
		t.Fatalf("expected non-empty SkippedRanges for unreadable sub-range, got none")
	}
	foundOrig18 := false
	for _, r := range res.SkippedRanges {
		if r.Start <= 18 && 18 <= r.End && r.Cause == model.SplitCauseUnreadable {
			foundOrig18 = true
		}
	}
	if !foundOrig18 {
		t.Fatalf("SkippedRanges must map composite line back to original N=18 with cause=%q, got %+v", model.SplitCauseUnreadable, res.SkippedRanges)
	}
}
