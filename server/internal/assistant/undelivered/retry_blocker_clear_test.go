package undelivered

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"pgregory.net/rapid"
)

func keepBackgroundBlockedMessage(t *testing.T, c *Component, id string) {
	t.Helper()
	_, err := c.KeepUndelivered(context.Background(), assistantwire.KeepUndeliveredParams{
		MachineID: "mac-a",
		SessionID: "conv1",
		Human:     true,
		Code:      assistantwire.CodeConversationBusy,
		Blocker:   proto.UndeliveredBlockerBackgroundTasks,
		BackgroundTasks: []proto.BlockingBackgroundTask{
			{Description: "go test ./...", StartedAt: time.Now().UTC().Add(-2 * time.Minute)},
		},
		BackgroundTasksCount: 1,
		Params: map[string]any{
			"text":          "continue after tests",
			"client_msg_id": id,
		},
	})
	if err != nil {
		t.Fatalf("KeepUndelivered: %v", err)
	}
}

func TestManualRetryAndWakeForClearStaleBackgroundTaskBlocker(t *testing.T) {
	t.Run("manual retry after GiveUp clears Blocker, BackgroundTasks, and StopAndSend eligibility", func(t *testing.T) {
		c, h := newBook(t)
		keepBackgroundBlockedMessage(t, c, "msg-bg-1")

		// Age the message past GiveUp so undeliveredPass transitions it to UndeliveredFailed.
		c.undelivered.mu.Lock()
		c.undelivered.st["conv1"][0].At = time.Now().UTC().Add(-GiveUp - time.Minute)
		c.undelivered.st["conv1"][0].NextAt = time.Now().UTC().Add(-time.Second)
		c.undelivered.mu.Unlock()
		c.undeliveredPass(context.Background(), time.Now().UTC())

		views, ok := c.Views(context.Background())
		if !ok || len(views["conv1"]) != 1 {
			t.Fatalf("views = %+v (%v)", views, ok)
		}
		failed := views["conv1"][0].Shown()
		if failed.State != proto.UndeliveredFailed {
			t.Fatalf("state after GiveUp = %q, want %q", failed.State, proto.UndeliveredFailed)
		}
		if failed.Blocker != "" || len(failed.BackgroundTasks) != 0 || failed.BackgroundTasksCount != 0 {
			t.Fatalf("GiveUp left stale blocker metadata on failed row: %+v", failed)
		}

		// Owner clicks Retry.
		c.Routes()
		retryRoute := h.Route("POST /api/v1/assistant/conversations/{id}/undelivered/{msg}/retry")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/assistant/conversations/conv1/undelivered/msg-bg-1/retry", nil)
		req.SetPathValue("id", "conv1")
		req.SetPathValue("msg", "msg-bg-1")
		rec := httptest.NewRecorder()
		retryRoute(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Retry status=%d body=%s", rec.Code, rec.Body)
		}

		views, _ = c.Views(context.Background())
		retried := views["conv1"][0].Shown()
		if retried.State != proto.UndeliveredWaiting {
			t.Fatalf("state after Retry = %q, want waiting", retried.State)
		}
		if retried.Blocker != "" || len(retried.BackgroundTasks) != 0 || retried.BackgroundTasksCount != 0 {
			t.Fatalf("Retry preserved stale background blocker metadata: %+v", retried)
		}

		// Stop-background-and-send must reject the retried message as not background-blocked.
		if _, status, err := (undeliveredStopOps{c}).BeginStop(context.Background(), "conv1", "msg-bg-1"); err == nil || status != http.StatusConflict {
			t.Fatalf("BeginStop on retried message = (%d, %v), want 409 conflict", status, err)
		}
	})

	t.Run("manual retry directly on a background-blocked waiting message clears Blocker and BackgroundTasks", func(t *testing.T) {
		c, h := newBook(t)
		keepBackgroundBlockedMessage(t, c, "msg-bg-direct")

		c.Routes()
		retryRoute := h.Route("POST /api/v1/assistant/conversations/{id}/undelivered/{msg}/retry")
		req := httptest.NewRequest(http.MethodPost, "/api/v1/assistant/conversations/conv1/undelivered/msg-bg-direct/retry", nil)
		req.SetPathValue("id", "conv1")
		req.SetPathValue("msg", "msg-bg-direct")
		rec := httptest.NewRecorder()
		retryRoute(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Retry status=%d body=%s", rec.Code, rec.Body)
		}

		views, _ := c.Views(context.Background())
		got := views["conv1"][0].Shown()
		if got.Blocker != "" || len(got.BackgroundTasks) != 0 || got.BackgroundTasksCount != 0 {
			t.Fatalf("direct Retry kept stale blocker metadata: %+v", got)
		}
		if _, status, err := (undeliveredStopOps{c}).BeginStop(context.Background(), "conv1", "msg-bg-direct"); err == nil || status != http.StatusConflict {
			t.Fatalf("BeginStop after direct Retry = (%d, %v), want 409 conflict", status, err)
		}
	})

	t.Run("WakeFor clears stale background-task blocker across failover rebind", func(t *testing.T) {
		c, _ := newBook(t)
		keepBackgroundBlockedMessage(t, c, "msg-bg-failover")

		c.WakeFor("mac-a", "conv1")
		views, _ := c.Views(context.Background())
		got := views["conv1"][0].Shown()
		if got.Blocker != "" || len(got.BackgroundTasks) != 0 || got.BackgroundTasksCount != 0 {
			t.Fatalf("WakeFor left stale background blocker metadata: %+v", got)
		}
	})
}

func TestClearWaitStateProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c, h := newBook(t)
		c.Routes()

		bgCount := rapid.IntRange(1, 5).Draw(rt, "bgCount")
		tasks := make([]proto.BlockingBackgroundTask, bgCount)
		for i := range tasks {
			tasks[i] = proto.BlockingBackgroundTask{Description: "job"}
		}
		_, err := c.KeepUndelivered(context.Background(), assistantwire.KeepUndeliveredParams{
			MachineID:            "mac-a",
			SessionID:            "conv1",
			Human:                true,
			Code:                 assistantwire.CodeConversationBusy,
			Blocker:              proto.UndeliveredBlockerBackgroundTasks,
			BackgroundTasks:      tasks,
			BackgroundTasksCount: bgCount,
			Params: map[string]any{
				"text":          "hello",
				"client_msg_id": "prop-msg",
			},
		})
		if err != nil {
			rt.Fatalf("KeepUndelivered: %v", err)
		}

		// Optionally set WaitRestart / CompactionEndedAt as could happen over prior retries.
		c.undelivered.mu.Lock()
		k := &c.undelivered.st["conv1"][0]
		k.WaitRestart = rapid.Bool().Draw(rt, "waitRestart")
		if rapid.Bool().Draw(rt, "compactionEnded") {
			k.CompactionEndedAt = time.Now().UTC().Add(-5 * time.Second)
		}
		c.undelivered.mu.Unlock()

		action := rapid.IntRange(0, 1).Draw(rt, "action")
		if action == 0 {
			retryRoute := h.Route("POST /api/v1/assistant/conversations/{id}/undelivered/{msg}/retry")
			req := httptest.NewRequest(http.MethodPost, "/api/v1/assistant/conversations/conv1/undelivered/prop-msg/retry", nil)
			req.SetPathValue("id", "conv1")
			req.SetPathValue("msg", "prop-msg")
			rec := httptest.NewRecorder()
			retryRoute(rec, req)
			if rec.Code != http.StatusOK {
				rt.Fatalf("Retry status=%d", rec.Code)
			}
		} else {
			c.WakeFor("mac-a", "conv1")
		}

		views, _ := c.Views(context.Background())
		m := views["conv1"][0]
		if m.Blocker != "" || len(m.BackgroundTasks) != 0 || m.BackgroundTasksCount != 0 ||
			m.WaitBackground || m.WaitIdle || m.WaitCompaction || m.WaitAvailable || m.WaitRestart || !m.CompactionEndedAt.IsZero() {
			rt.Fatalf("stale wait/blocker state survived action=%d: %+v", action, m)
		}
	})
}
