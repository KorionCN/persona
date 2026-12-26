package curate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/history"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/kbsrc"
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
				"2025-05-10": "- 09:00 Alex Rivera: Our seasonal allergy checkup at Maple Clinic is scheduled for 2025-05-18 at 10:00.\n" +
					"- 09:05 Alex Rivera: We renewed the apartment lease for Harbor Building unit 4B through 2026-05-31.\n" +
					"- 09:10 Alex Rivera: I always keep printed backup travel documents in the front zipper pocket.\n",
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
	      "kind": "fact",
	      "claim": "The seasonal allergy checkup at Maple Clinic is scheduled for 2025-05-18.",
	      "about": "Maple Clinic",
	      "when": "2025-05-18",
	      "sensitive": "health",
	      "impact": "Remember the Maple Clinic appointment date.",
	      "evidence": [{"n": 1, "quote": "seasonal allergy checkup at Maple Clinic is scheduled for 2025-05-18", "speaker": "Alex Rivera"}]
	    },
	    {
	      "kind": "fact",
	      "claim": "The Harbor Building unit 4B lease was renewed through 2026-05-31.",
	      "about": "Harbor Building",
	      "when": "2025-05-10",
	      "impact": "Track the Harbor Building unit 4B lease end date.",
	      "evidence": [{"n": 2, "quote": "renewed the apartment lease for Harbor Building unit 4B through 2026-05-31", "speaker": "Alex Rivera"}]
	    },
	    {
	      "kind": "fact",
	      "claim": "Hallucinated claim with a fabricated quote.",
	      "about": "nobody",
	      "when": "2025-05-10",
	      "impact": "Should never survive verification.",
	      "evidence": [{"n": 1, "quote": "this quote does not exist anywhere in the chat", "speaker": "Alex Rivera"}]
	    }
	  ],
	  "observations": [
	    {
	      "facet": "persona",
	      "type": "habit",
	      "text": "Keeps printed backup travel documents in the front zipper pocket.",
	      "domain": "life",
	      "kind": "trait",
	      "ctx": "real",
	      "evidence": [{"n": 3, "quote": "keep printed backup travel documents in the front zipper pocket", "speaker": "Alex Rivera"}]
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
			if !e.HasCategory(entry.CatHealth) {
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
					"- 10:05 Alex Rivera: I ride the north river loop on Sunday mornings whenever the trail is dry.\n",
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
	      "text": "Commutes by folding bicycle every weekday and prefers steel frames.",
	      "domain": "life",
	      "kind": "trait",
	      "ctx": "real",
	      "evidence": [{"n": 1, "quote": "commute by folding bicycle every weekday and prefer steel frames", "speaker": "Jordan Lee"}]
	    },
	    {
	      "facet": "persona",
	      "type": "habit",
	      "text": "Rides the north river loop on Sunday mornings when the trail is dry.",
	      "domain": "life",
	      "kind": "trait",
	      "ctx": "real",
	      "evidence": [{"n": 2, "quote": "ride the north river loop on Sunday mornings whenever the trail is dry", "speaker": "Alex Rivera"}]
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
				"2025-04-01": "- 09:00 Alex Rivera: The cedar greenhouse roof inspection passed on 2025-04-01 with zero leaks found.\n" +
					"- 09:05 Taylor Kim: Great news, I logged the inspection certificate.\n",
				"2025-04-02": "- 08:30 Taylor Kim: Did the pump replacement arrive today?\n" +
					"- 08:45 Alex Rivera: Yes, the solar irrigation pump installation completed on 2025-04-02 for bed 3.\n",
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
	    "kind": "fact",
	    "claim": "The cedar greenhouse roof inspection passed on 2025-04-01 with zero leaks.",
	    "about": "cedar greenhouse",
	    "when": "2025-04-01",
	    "impact": "No roof repair is needed for the cedar greenhouse.",
	    "evidence": [{"n": 1, "quote": "cedar greenhouse roof inspection passed on 2025-04-01 with zero leaks", "speaker": "Alex Rivera"}]
	  }],
	  "observations": []
	}`
	singleAns2 := `{
	  "summary": [],
	  "facts": [{
	    "kind": "fact",
	    "claim": "The solar irrigation pump installation completed on 2025-04-02 for bed 3.",
	    "about": "bed 3",
	    "when": "2025-04-02",
	    "impact": "Bed 3 now runs on the solar irrigation pump.",
	    "evidence": [{"n": 2, "quote": "solar irrigation pump installation completed on 2025-04-02 for bed 3", "speaker": "Alex Rivera"}]
	  }],
	  "observations": []
	}`
	// In merged mode, day1 has composite lines 1..2 and day2 has composite lines 3..4,
	// so day2's original line 2 is composite line 4.
	mergedAns := `{
	  "summary": [],
	  "facts": [
	    {
	      "kind": "fact",
	      "claim": "The cedar greenhouse roof inspection passed on 2025-04-01 with zero leaks.",
	      "about": "cedar greenhouse",
	      "when": "2025-04-01",
	      "impact": "No roof repair is needed for the cedar greenhouse.",
	      "evidence": [{"n": 1, "quote": "cedar greenhouse roof inspection passed on 2025-04-01 with zero leaks", "speaker": "Alex Rivera"}]
	    },
	    {
	      "kind": "fact",
	      "claim": "The solar irrigation pump installation completed on 2025-04-02 for bed 3.",
	      "about": "bed 3",
	      "when": "2025-04-02",
	      "impact": "Bed 3 now runs on the solar irrigation pump.",
	      "evidence": [{"n": 4, "quote": "solar irrigation pump installation completed on 2025-04-02 for bed 3", "speaker": "Alex Rivera"}]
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
		cSingle.Observe(e)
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
		cMerged.Observe(e)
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
		cSingle.Observe(e)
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
	gotLive := c.Observe(makeHist(liveText))
	gotDel := c.Observe(makeHist(delText))
	gotRet := c.Observe(makeHist(retText))
	gotEdit := c.Observe(makeHist(editText))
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
