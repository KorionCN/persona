package archive

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/sdk/go/ext"
	"pgregory.net/rapid"
)

func TestRecordStoreReconcileMatchesMemoryWhenBatchUploadsAndDeletesSameUUID(t *testing.T) {
	ctx := t.Context()
	mem := NewMemoryStore()
	rec, _, _ := newArchiveTestStore(t)
	enableArchive(t, ctx, mem, rec)
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	// Generation 1 seeds two live samples that will NOT appear in generation 2.
	gen1 := archiveTestBatch("overlap-gen1", 1, []int{1, 2})
	if _, err := mem.CommitBatch(ctx, gen1, now); err != nil {
		t.Fatalf("mem gen1: %v", err)
	}
	if _, err := rec.CommitBatch(ctx, gen1, now); err != nil {
		t.Fatalf("rec gen1: %v", err)
	}

	// Generation 2 completes backfill with two brand-new UUIDs that are BOTH
	// uploaded and deleted in the same batch. Net live samples in gen 2 = 0,
	// total live = 2, so SweepAllowed(0, 2) is false and reconcile must HOLD.
	gen2 := archiveTestBatch("overlap-gen2", 2, []int{3, 4})
	gen2.Phase = PhaseBackfill
	gen2.Complete = true
	gen2.Deleted = []SampleUUID{gen2.Samples[0].UUID, gen2.Samples[1].UUID}

	memRes, err := mem.CommitBatch(ctx, gen2, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("mem gen2: %v", err)
	}
	recRes, err := rec.CommitBatch(ctx, gen2, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("rec gen2: %v", err)
	}

	if memRes.Reconcile != ReconcileHeld || memRes.Swept != 0 {
		t.Fatalf("memory store sanity check failed: %+v", memRes)
	}
	if recRes.Reconcile != memRes.Reconcile || recRes.Swept != memRes.Swept {
		t.Fatalf("record store reconcile = (%s, swept=%d), want memory parity (%s, swept=%d)",
			recRes.Reconcile, recRes.Swept, memRes.Reconcile, memRes.Swept)
	}
}

func seedNearLimitLiveSample(t *testing.T, host *fakeArchiveHost, id string) {
	t.Helper()
	host.mu.Lock()
	defer host.mu.Unlock()
	rec := host.records[colSamples][id]
	raw, err := base64.StdEncoding.Strict().DecodeString(rec.DataB64)
	if err != nil {
		t.Fatal(err)
	}
	var dto sampleDTO
	if err := json.Unmarshal(raw, &dto); err != nil {
		t.Fatal(err)
	}
	dto.Extra = json.RawMessage(storedObjectOfSize(inlineFieldBytes-8, 'e'))
	associations := make([]Association, 0, 256)
	for i := 0; i < 256; i++ {
		candidate := append(associations, Association{
			UUID: SampleUUID("aaaaaaaa-aaaa-5aaa-8aaa-aaaaaaaaaaaa"),
			Of:   SampleType(strings.Repeat("t", 110)),
		})
		if len(mustJSON(candidate)) > inlineFieldBytes-64 {
			break
		}
		associations = candidate
	}
	dto.Associations = associations
	dto.AssociationsPart = nil
	dto.ExtraPart = nil
	dto.MetadataPart = nil

	// Pick the largest metadata payload that keeps the live DTO under RecordValueBytes
	// so adding Reason + DeletedAt during reconcile pushes it over the cap.
	low, high := 0, inlineFieldBytes
	best := -1
	for low <= high {
		mid := (low + high) / 2
		dto.Metadata = json.RawMessage(storedObjectOfSize(mid, 'm'))
		if len(mustJSON(dto)) < ext.RecordValueBytes {
			best = mid
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	if best < 0 {
		t.Fatal("failed to construct near-limit live sample DTO")
	}
	dto.Metadata = json.RawMessage(storedObjectOfSize(best, 'm'))

	// Confirm the tombstone indeed crosses RecordValueBytes without fitting.
	probe := dto
	probe.Op = OpDelete
	probe.Reason = DeletedByReconcile
	probe.DeletedAt = At(time.Date(2026, 12, 23, 12, 5, 0, 0, time.UTC))
	if len(mustJSON(probe)) < ext.RecordValueBytes {
		t.Fatalf("expected unfitted reconcile tombstone to cross cap: live=%d tombstone=%d cap=%d",
			len(mustJSON(dto)), len(mustJSON(probe)), ext.RecordValueBytes)
	}

	rec.DataB64 = base64.StdEncoding.EncodeToString(mustJSON(dto))
	host.records[colSamples][id] = rec
}

func TestRecordStoreReconcileTombstoneFitsNearLimitSample(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		name := "single_tx"
		if chunked {
			name = "chunked_sweep"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store, _, host := newArchiveTestStore(t)
			enableArchive(t, ctx, NewMemoryStore(), store)
			now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

			// Seed sample 1 (will become stale) and sample 2 (kept in gen 2).
			gen1 := archiveTestBatch("fit-gen1-"+name, 1, []int{1, 2})
			if _, err := store.CommitBatch(ctx, gen1, now); err != nil {
				t.Fatalf("gen1: %v", err)
			}
			staleID := gen1.Samples[0].UUID
			seedNearLimitLiveSample(t, host, string(staleID))

			if chunked {
				origOps := archiveMaxBatchOps
				origChunk := sweepChunkOps
				archiveMaxBatchOps = 6
				sweepChunkOps = 1
				t.Cleanup(func() {
					archiveMaxBatchOps = origOps
					sweepChunkOps = origChunk
				})
			}

			// Complete gen 2 observing only sample 2 -> SweepAllowed(1, 2) == true.
			gen2 := archiveTestBatch("fit-gen2-"+name, 2, []int{2})
			gen2.Phase = PhaseBackfill
			gen2.Complete = true
			res, err := store.CommitBatch(ctx, gen2, now.Add(time.Minute))
			if err != nil {
				t.Fatalf("gen2 reconcile failed: %v", err)
			}
			if res.Reconcile != ReconcileSwept || res.Swept != 1 {
				t.Fatalf("got reconcile=(%s, swept=%d), want (swept, 1)", res.Reconcile, res.Swept)
			}

			// Verify the swept tombstone and its chunked parts remain readable.
			changes, err := store.Changes(ctx, 0, 10, nil)
			if err != nil {
				t.Fatalf("Changes after reconcile: %v", err)
			}
			found := false
			for _, item := range changes.Changes {
				if item.UUID == staleID {
					found = true
					if item.Op != OpDelete || item.Reason != DeletedByReconcile {
						t.Fatalf("stale item = (%s, %s), want (delete, reconcile)", item.Op, item.Reason)
					}
				}
			}
			if !found {
				t.Fatalf("swept sample %s missing from Changes", staleID)
			}
		})
	}
}

func TestRecordStoreReconcileOverlapParityProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ctx := t.Context()
		mem := NewMemoryStore()
		rec, _, _ := newArchiveTestStore(t)
		enableArchive(t, ctx, mem, rec)
		baseTime := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

		// Seed initial generation 1 live samples (IDs 1..seedCount).
		seedCount := rapid.IntRange(1, 5).Draw(rt, "seedCount")
		seedIDs := make([]int, seedCount)
		for i := 0; i < seedCount; i++ {
			seedIDs[i] = i + 1
		}
		gen1 := archiveTestBatch("prop-gen1", 1, seedIDs)
		if _, err := mem.CommitBatch(ctx, gen1, baseTime); err != nil {
			rt.Fatalf("mem gen1: %v", err)
		}
		if _, err := rec.CommitBatch(ctx, gen1, baseTime); err != nil {
			rt.Fatalf("rec gen1: %v", err)
		}

		// Build generation 2 backfill batch with arbitrary uploads and deletions
		// drawn from existing IDs (1..seedCount) and new IDs (seedCount+1..seedCount+4).
		poolSize := seedCount + 4
		var uploadIDs []int
		var deleteIDs []SampleUUID
		for id := 1; id <= poolSize; id++ {
			if rapid.Bool().Draw(rt, fmt.Sprintf("up_%d", id)) {
				uploadIDs = append(uploadIDs, id)
			}
			if rapid.Bool().Draw(rt, fmt.Sprintf("del_%d", id)) {
				deleteIDs = append(deleteIDs, testUUID(id))
			}
		}
		gen2 := archiveTestBatch("prop-gen2", 2, uploadIDs)
		gen2.Phase = PhaseBackfill
		gen2.Complete = true
		gen2.Deleted = deleteIDs

		memRes, memErr := mem.CommitBatch(ctx, gen2, baseTime.Add(time.Minute))
		recRes, recErr := rec.CommitBatch(ctx, gen2, baseTime.Add(time.Minute))
		if (memErr == nil) != (recErr == nil) {
			rt.Fatalf("error mismatch: mem=%v rec=%v", memErr, recErr)
		}
		if memErr != nil {
			return
		}
		if recRes.Reconcile != memRes.Reconcile || recRes.Swept != memRes.Swept ||
			recRes.Inserted != memRes.Inserted || recRes.Deleted != memRes.Deleted ||
			recRes.Revised != memRes.Revised || recRes.Revived != memRes.Revived ||
			recRes.Unchanged != memRes.Unchanged {
			rt.Fatalf("result mismatch:\n  mem=%+v\n  rec=%+v", memRes, recRes)
		}

		memLive, err := mem.Samples(ctx, SampleQuery{Of: gen2.Of, Limit: 50})
		if err != nil {
			rt.Fatalf("mem Samples: %v", err)
		}
		recLive, err := rec.Samples(ctx, SampleQuery{Of: gen2.Of, Limit: 50})
		if err != nil {
			rt.Fatalf("rec Samples: %v", err)
		}
		if len(memLive.Samples) != len(recLive.Samples) {
			rt.Fatalf("live count mismatch: mem=%d rec=%d", len(memLive.Samples), len(recLive.Samples))
		}
		for i := range memLive.Samples {
			if memLive.Samples[i].UUID != recLive.Samples[i].UUID {
				rt.Fatalf("live item %d mismatch: mem=%s rec=%s", i, memLive.Samples[i].UUID, recLive.Samples[i].UUID)
			}
		}
	})
}
