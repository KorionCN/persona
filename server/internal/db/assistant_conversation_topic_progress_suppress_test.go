package db

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"pgregory.net/rapid"
)

type fakeTopicProgressRow struct {
	boardVersion int64
	fingerprint  string
}

type fakeTopicProgressTx struct {
	pgx.Tx
	convID       string
	boardVersion int64
	topics       map[string]bool // true = live automatic (user_override=false, deleted_at IS NULL)
	progress     map[string]fakeTopicProgressRow
}

func (f *fakeTopicProgressTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(sql, "UPDATE assistant_conversation_topic_progress"):
		// Carry-forward update checks b.version=$2.
		if len(args) >= 2 && args[1].(int64) == f.boardVersion {
			for id, row := range f.progress {
				if f.topics[id] {
					row.boardVersion = f.boardVersion
					f.progress[id] = row
				}
			}
		}
		return pgconn.NewCommandTag("UPDATE 0"), nil
	case strings.Contains(sql, "DELETE FROM assistant_conversation_topic_progress"):
		convID := args[0].(string)
		topicID := args[1].(string)
		if convID != f.convID || !f.topics[topicID] {
			return pgconn.NewCommandTag("DELETE 0"), nil
		}
		row, exists := f.progress[topicID]
		if !exists {
			return pgconn.NewCommandTag("DELETE 0"), nil
		}
		// Enforce board-version fence only when the SQL actually predicates on board version.
		fencesBoard := strings.Contains(sql, "b.version=$3") || strings.Contains(sql, "b.version = $3")
		fencesRow := strings.Contains(sql, "p.board_version <= $3") || strings.Contains(sql, "p.board_version<=$3")
		if fencesBoard && len(args) >= 3 && f.boardVersion != args[2].(int64) {
			return pgconn.NewCommandTag("DELETE 0"), nil
		}
		if fencesRow && len(args) >= 3 && row.boardVersion > args[2].(int64) {
			return pgconn.NewCommandTag("DELETE 0"), nil
		}
		delete(f.progress, topicID)
		return pgconn.NewCommandTag("DELETE 1"), nil
	case strings.Contains(sql, "INSERT INTO assistant_conversation_topic_progress"):
		convID := args[0].(string)
		topicID := args[1].(string)
		bv := args[2].(int64)
		fp := args[6].(string)
		if convID != f.convID || !f.topics[topicID] || f.boardVersion != bv {
			return pgconn.NewCommandTag("INSERT 0 0"), nil
		}
		if existing, ok := f.progress[topicID]; ok && existing.boardVersion > bv {
			return pgconn.NewCommandTag("INSERT 0 0"), nil
		}
		f.progress[topicID] = fakeTopicProgressRow{boardVersion: bv, fingerprint: fp}
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	default:
		return pgconn.CommandTag{}, fmt.Errorf("unexpected Exec SQL: %s", sql)
	}
}

func TestApplyAssistantConversationTopicProgressSuppressFencesStaleBoardVersion(t *testing.T) {
	ctx := context.Background()
	key := conversationTopicTestKey()
	fp2 := fmt.Sprintf("%064x", 2)

	// Board has already advanced to version 2 with committed progress from pass 2.
	ftx := &fakeTopicProgressTx{
		convID:       key.LogicalConversationID,
		boardVersion: 2,
		topics:       map[string]bool{"topic-a": true},
		progress: map[string]fakeTopicProgressRow{
			"topic-a": {boardVersion: 2, fingerprint: fp2},
		},
	}

	// A delayed sidecar transaction from older board version 1 with ProgressSuppressed=true
	// must NOT delete the newer version 2 progress row.
	staleBoard := conversationTopicProgressTestBoard(1, "item-1", "fresh")
	staleTopic := conversationTopicTestTopic("topic-a")
	staleTopic.ProgressSuppressed = true

	if err := applyAssistantConversationTopicProgressTx(ctx, ftx, key, 1, staleBoard, []AssistantConversationTopicRow{staleTopic}); err != nil {
		t.Fatalf("stale applyAssistantConversationTopicProgressTx: %v", err)
	}
	got, ok := ftx.progress["topic-a"]
	if !ok || got.boardVersion != 2 || got.fingerprint != fp2 {
		t.Fatalf("stale v1 ProgressSuppressed deleted or altered newer v2 progress: exists=%v got=%+v", ok, got)
	}

	// Suppressing at the current board version 2 must delete the row.
	curBoard := conversationTopicProgressTestBoard(2, "item-2", "fresh")
	curTopic := conversationTopicTestTopic("topic-a")
	curTopic.ProgressSuppressed = true
	if err := applyAssistantConversationTopicProgressTx(ctx, ftx, key, 2, curBoard, []AssistantConversationTopicRow{curTopic}); err != nil {
		t.Fatalf("current applyAssistantConversationTopicProgressTx: %v", err)
	}
	if _, ok := ftx.progress["topic-a"]; ok {
		t.Fatal("current v2 ProgressSuppressed did not delete topic-a progress")
	}
}

func TestApplyAssistantConversationTopicProgressVersionFenceRapid(t *testing.T) {
	ctx := context.Background()
	key := conversationTopicTestKey()

	rapid.Check(t, func(rt *rapid.T) {
		ftx := &fakeTopicProgressTx{
			convID:       key.LogicalConversationID,
			boardVersion: 1,
			topics:       map[string]bool{"topic-a": true},
			progress:     map[string]fakeTopicProgressRow{},
		}
		var modelExists bool
		var modelVer int64
		var modelFP string

		steps := rapid.IntRange(1, 20).Draw(rt, "steps")
		for step := 0; step < steps; step++ {
			if rapid.Bool().Draw(rt, fmt.Sprintf("advance_%d", step)) {
				ftx.boardVersion++
			}
			// Simulate sidecar executions arriving for either the current board version or a stale earlier version.
			callVersion := rapid.Int64Range(1, ftx.boardVersion).Draw(rt, fmt.Sprintf("callVer_%d", step))
			suppress := rapid.Bool().Draw(rt, fmt.Sprintf("suppress_%d", step))

			board := conversationTopicProgressTestBoard(callVersion, "item-1", "fresh")
			topic := conversationTopicTestTopic("topic-a")
			fp := fmt.Sprintf("%064x", step+1)
			if suppress {
				topic.ProgressSuppressed = true
			} else {
				topic = conversationTopicTestProgress(topic, step+1, fmt.Sprintf("delta-%d", step))
			}

			if err := applyAssistantConversationTopicProgressTx(ctx, ftx, key, callVersion, board, []AssistantConversationTopicRow{topic}); err != nil {
				rt.Fatalf("step %d: %v", step, err)
			}

			// Model: only sidecar calls matching the current board version can mutate progress.
			if callVersion == ftx.boardVersion {
				if suppress {
					modelExists = false
					modelVer = 0
					modelFP = ""
				} else {
					modelExists = true
					modelVer = callVersion
					modelFP = fp
				}
			}

			got, ok := ftx.progress["topic-a"]
			if ok != modelExists {
				rt.Fatalf("step %d (board=%d call=%d suppress=%v): exists=%v, want %v", step, ftx.boardVersion, callVersion, suppress, ok, modelExists)
			}
			if ok && (got.boardVersion != modelVer || got.fingerprint != modelFP) {
				rt.Fatalf("step %d (board=%d call=%d): got=%+v, want ver=%d fp=%s", step, ftx.boardVersion, callVersion, got, modelVer, modelFP)
			}
		}
	})
}

func TestApplyAssistantConversationTopicProgressSuppressFenceRealPostgres(t *testing.T) {
	d, ctx := openConversationTopicDB(t), context.Background()
	key := conversationTopicTestKey()

	// Create board v1 with topic-a.
	v1, err := d.ApplyAssistantConversationTopicsAutomaticWithProgress(ctx, key, 0,
		conversationTopicProgressTestBoard(1, "item-1", "fresh"), []AssistantConversationTopicRow{
			conversationTopicTestProgress(conversationTopicTestTopic("topic-a"), 1, "Initial delta."),
		})
	if err != nil || v1.Board.Version != 1 {
		t.Fatalf("create v1: %+v, %v", v1, err)
	}

	// Advance board to v2 with fresh progress.
	b2 := conversationTopicProgressTestBoard(2, "item-2", "fresh")
	b2.UpdatedAt = b2.UpdatedAt.Add(time.Second)
	t2 := conversationTopicTestTopic("topic-a")
	t2.SourceItemID = "item-2"
	v2, err := d.ApplyAssistantConversationTopicsAutomaticWithProgress(ctx, key, 1, b2, []AssistantConversationTopicRow{
		conversationTopicTestProgress(t2, 2, "Newer v2 delta."),
	})
	if err != nil || v2.Board.Version != 2 {
		t.Fatalf("create v2: %+v, %v", v2, err)
	}

	// Replay a delayed sidecar suppression from board v1; it must not delete v2's progress.
	staleTopic := conversationTopicTestTopic("topic-a")
	staleTopic.ProgressSuppressed = true
	if err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		return applyAssistantConversationTopicProgressTx(ctx, tx, key, 1, v1.Board, []AssistantConversationTopicRow{staleTopic})
	}); err != nil {
		t.Fatalf("stale sidecar tx: %v", err)
	}

	rows := conversationTopicProgressRows(t, d, key.Space)
	if len(rows) != 1 || rows[0].BoardVersion != 2 || rows[0].LatestFingerprint != fmt.Sprintf("%064x", 2) {
		t.Fatalf("stale v1 suppression clobbered v2 progress: %+v", rows)
	}
}
