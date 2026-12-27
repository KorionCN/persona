//go:build !assistant_shard || assistant_conversation

package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/convswitch"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A switch chosen while its conversation works (docs/protocol/protocol.md "Queuing a switch behind the current work").
// The tests use only the HTTP routes, the send path and the fake computer, on a real database.

type queuedSwitchRig struct {
	*conversationSwitchTestRig
	t  *testing.T
	mu sync.Mutex
	// sent is each delivery as "message>computer session", in the order the computers got them.
	sent   []string
	refuse map[string]error // by session prefix
}

type queuedSwitchState struct {
	Epoch       int64 `json:"epoch"`
	QueueSwitch bool  `json:"queue_switch"`
	Waiting     *struct {
		OperationID                           string `json:"operation_id"`
		MachineID                             string `json:"machine_id"`
		Phase, Launcher, Model, Effort, Error string
	} `json:"queued_switch"`
}

func newQueuedSwitchRig(t *testing.T) *queuedSwitchRig {
	r := &queuedSwitchRig{conversationSwitchTestRig: newConversationSwitchTestRig(t), t: t, refuse: map[string]error{}}
	r.allowNonBatchPrepare = true
	r.f.answerNode(DeviceAssistantSend, func(_ string, raw json.RawMessage) (any, error) {
		var p struct {
			ID      string `json:"client_msg_id"`
			Session string `json:"session_id"`
		}
		_ = json.Unmarshal(raw, &p)
		r.mu.Lock()
		defer r.mu.Unlock()
		for prefix, err := range r.refuse {
			if strings.HasPrefix(p.Session, prefix) {
				return nil, err
			}
		}
		r.sent = append(r.sent, p.ID+">"+p.Session)
		return map[string]string{"session_id": p.Session}, nil
	})
	return r
}

func (r *queuedSwitchRig) deliveries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sent)
}

func (r *queuedSwitchRig) call(method, path, body string) (int, string) {
	r.t.Helper()
	code, raw := conversationSwitchTestCall(r.t, r.s, method, "/api/v1/assistant/conversations/busy-chat/"+path, "", body)
	return code, string(raw)
}

func (r *queuedSwitchRig) queue(operation, launcher, model string) {
	r.t.Helper()
	code, raw := r.call(http.MethodPost, "switch", fmt.Sprintf(`{"source_machine_id":"server","operation_id":%q,"expected_epoch":1,"machine_id":"server","launcher":%q,"model":%q,"effort":"max","queue":true}`, operation, launcher, model))
	if code != http.StatusOK || !strings.Contains(raw, `"phase":"queued"`) {
		r.t.Fatalf("queue %s: %d %s", operation, code, raw)
	}
}

func (r *queuedSwitchRig) state() queuedSwitchState {
	r.t.Helper()
	code, raw := r.call(http.MethodGet, "segments?machine_id=server", "")
	var out queuedSwitchState
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &out) != nil {
		r.t.Fatalf("segments: %d %s", code, raw)
	}
	return out
}

func (r *queuedSwitchRig) phase(operation string) (phase, reason string) {
	r.t.Helper()
	code, raw := r.call(http.MethodGet, "switch/"+operation+"?machine_id=server", "")
	var out struct{ Phase, Error string }
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &out) != nil {
		r.t.Fatalf("switch %s: %d %s", operation, code, raw)
	}
	return out.Phase, out.Error
}

// send is a client's message on its way through the manager: to the computer at once, or into the durable queue.
func (r *queuedSwitchRig) send(id string) {
	r.t.Helper()
	raw, _ := json.Marshal(map[string]any{"session_id": "busy-chat", "text": id + " words", "client_msg_id": id})
	_, handled, err := r.s.logicalCall(r.t.Context(), "server", DeviceAssistantSend, raw)
	if !handled && err == nil {
		_, err = r.f.DeviceCall(r.t.Context(), DeviceCall{Device: "server", Method: DeviceAssistantSend, Params: raw})
	}
	if err != nil {
		r.t.Fatalf("send %s: %v", id, err)
	}
}

// pass runs what the manager does on its own: the switch book, then the segment sweep.
func (r *queuedSwitchRig) pass() {
	r.t.Helper()
	if _, err := r.s.convswitch().Refresh(context.Background()); err != nil {
		r.t.Fatal(err)
	}
	r.s.logicalSweep(context.Background())
	conversationSwitchTestSettle(r.t, r.s)
}

func (r *queuedSwitchRig) until(what string, ok func() bool) {
	r.t.Helper()
	waitFor(r.t, what, func() bool { r.pass(); return ok() })
}

// wantSent waits for want and sees that nothing follows.
func (r *queuedSwitchRig) wantSent(want ...string) {
	r.t.Helper()
	r.until(fmt.Sprint("deliveries ", want), func() bool { return len(r.deliveries()) >= len(want) })
	for range 3 {
		r.pass()
	}
	if got := r.deliveries(); !slices.Equal(got, want) {
		r.t.Fatalf("deliveries %v, want %v", got, want)
	}
}

func (r *queuedSwitchRig) undelivered() map[string]proto.UndeliveredMessage {
	r.t.Helper()
	views, ok := r.s.logicalHistory().LogicalUndeliveredViews(r.t.Context())
	if !ok {
		r.t.Fatal("undelivered messages could not be read")
	}
	out := map[string]proto.UndeliveredMessage{}
	for _, m := range views[[2]string{"server", "busy-chat"}] {
		out[m.ID] = m
	}
	return out
}

func TestQueuedSwitchRunsAfterTheTurnAndDeliversOnce(t *testing.T) {
	r := newQueuedSwitchRig(t)
	r.queue("op-1", "fallback", "new-model")
	st := r.state()
	if !st.QueueSwitch || st.Waiting == nil || st.Waiting.Phase != "queued" || st.Waiting.OperationID != "op-1" ||
		st.Waiting.MachineID != "server" || st.Waiting.Launcher != "fallback" || st.Waiting.Model != "new-model" || st.Waiting.Effort != "max" {
		t.Fatalf("the waiting target is not shown: %+v", st)
	}
	r.queue("op-1", "fallback", "new-model") // a retry after a lost answer
	for _, id := range []string{"m1", "m2", "m2", "m3"} {
		r.send(id)
	}
	r.wantWaiting("the switch did not wait for the turn")
	for _, call := range conversationSwitchTestAllCalls(r.conversationSwitchTestRig) {
		if call.Method == "session.interrupt" || call.Method == "assistant.segment.retire" {
			t.Fatalf("the running turn was disturbed: %s", call.Method)
		}
	}
	if m := r.undelivered(); len(m) != 3 || m["m1"].Reason != proto.UndeliveredSwitchPending || m["m1"].State != proto.UndeliveredWaiting {
		t.Fatalf("kept messages do not say what they wait for: %+v", m)
	}
	r.setTurn(proto.StatusIdle)
	r.wantSent("m1>prepared-chat-1", "m2>prepared-chat-1", "m3>prepared-chat-1")
	r.send("m1") // a client that sends again
	r.send("m4")
	r.wantSent("m1>prepared-chat-1", "m2>prepared-chat-1", "m3>prepared-chat-1", "m4>prepared-chat-1")
	if st := r.state(); st.Waiting != nil || st.Epoch != 2 {
		t.Fatalf("after the switch: %+v", st)
	}
	if p := conversationSwitchTestPreparations(r.conversationSwitchTestRig); len(p) != 1 || p[0]["launcher"] != "fallback" || p[0]["model"] != "new-model" || p[0]["effort"] != "max" {
		t.Fatalf("prepared targets: %+v", p)
	}
	if code, raw := r.call(http.MethodDelete, "switch/op-1?machine_id=server", ""); code != http.StatusConflict {
		t.Fatalf("cancel after the switch: %d %s", code, raw)
	}
}

func TestQueuedSwitchCancel(t *testing.T) {
	r := newQueuedSwitchRig(t)
	r.queue("op-1", "fallback", "new-model")
	r.send("m1")
	for range 2 { // two clients
		if code, raw := r.call(http.MethodDelete, "switch/op-1?machine_id=server", ""); code != http.StatusOK || !strings.Contains(raw, `"cancelled"`) {
			t.Fatalf("cancel: %d %s", code, raw)
		}
	}
	if code, _ := r.call(http.MethodDelete, "switch/op-other?machine_id=server", ""); code != http.StatusNotFound {
		t.Fatalf("cancel of an unknown switch: %d", code)
	}
	r.setTurn(proto.StatusIdle)
	r.wantSent("m1>busy-chat")
	if st := r.state(); st.Waiting != nil || st.Epoch != 1 || len(conversationSwitchTestPreparations(r.conversationSwitchTestRig)) != 0 {
		t.Fatalf("after the cancel: %+v", st)
	}
	code, raw := r.call(http.MethodPost, "switch", `{"source_machine_id":"server","operation_id":"op-2","expected_epoch":1,"machine_id":"server","launcher":"other","queue":true}`)
	if code != http.StatusOK || !strings.Contains(raw, `"phase":"preparing"`) {
		t.Fatalf("a settled conversation switches at once: %d %s", code, raw)
	}
	r.until("the switch to activate", func() bool { return r.state().Epoch == 2 })
}

func TestQueuedSwitchLastChoiceWins(t *testing.T) {
	t.Run("another connection", func(t *testing.T) {
		r := newQueuedSwitchRig(t)
		r.queue("op-1", "fallback", "first-model")
		r.send("m1")
		r.queue("op-2", "other", "second-model")
		if st := r.state(); st.Waiting == nil || st.Waiting.OperationID != "op-2" || st.Waiting.Model != "second-model" {
			t.Fatalf("shown target: %+v", st.Waiting)
		}
		if phase, reason := r.phase("op-1"); phase != "rejected" || reason == "" {
			t.Fatalf("replaced switch: %s %q", phase, reason)
		}
		r.setTurn(proto.StatusIdle)
		r.wantSent("m1>prepared-chat-1")
		if p := conversationSwitchTestPreparations(r.conversationSwitchTestRig); len(p) != 1 || p[0]["launcher"] != "other" || p[0]["model"] != "second-model" {
			t.Fatalf("prepared targets: %+v", p)
		}
	})
	t.Run("two clients at once", func(t *testing.T) {
		r := newQueuedSwitchRig(t)
		var wg sync.WaitGroup
		codes := make([]int, 6)
		for i := range codes {
			wg.Go(func() {
				codes[i], _ = r.call(http.MethodPost, "switch", fmt.Sprintf(`{"source_machine_id":"server","operation_id":"op-%d","expected_epoch":1,"machine_id":"server","launcher":"fallback","model":"model-%d","queue":true}`, i, i))
			})
		}
		wg.Wait()
		st := r.state()
		if st.Waiting == nil || st.Waiting.Phase != "queued" {
			t.Fatalf("no switch waits: %+v, answers %v", st, codes)
		}
		r.send("m1")
		r.setTurn(proto.StatusIdle)
		r.wantSent("m1>prepared-chat-1")
		if p := conversationSwitchTestPreparations(r.conversationSwitchTestRig); len(p) != 1 || p[0]["model"] != st.Waiting.Model {
			t.Fatalf("prepared %+v, want only %s", p, st.Waiting.Model)
		}
	})
}

func TestQueuedSwitchSurvivesRestart(t *testing.T) {
	r := newQueuedSwitchRig(t)
	r.queue("op-1", "fallback", "new-model")
	r.send("m1")
	r.restart()
	if st := r.state(); st.Waiting == nil || st.Waiting.OperationID != "op-1" || st.Waiting.Phase != "queued" {
		t.Fatalf("a restart lost the waiting switch: %+v", st)
	}
	r.send("m2")
	r.wantSent()
	r.setTurn(proto.StatusIdle)
	r.wantSent("m1>prepared-chat-1", "m2>prepared-chat-1")
}

func TestQueuedSwitchAfterAFailedOrStoppedTurn(t *testing.T) {
	for name, end := range map[string]func(*proto.Session){
		"failed":  func(s *proto.Session) { s.TurnError, s.TurnErrorCode = "upstream error", "server_error" },
		"stopped": func(s *proto.Session) { s.Status = proto.StatusDone },
	} {
		t.Run(name, func(t *testing.T) {
			r := newQueuedSwitchRig(t)
			r.queue("op-1", "fallback", "new-model")
			r.send("m1")
			if name == "stopped" {
				raw := json.RawMessage(`{"session_id":"busy-chat"}`)
				r.f.answerNode("session.interrupt", func(string, json.RawMessage) (any, error) { return map[string]bool{"ok": true}, nil })
				if _, _, err := r.s.logicalCall(t.Context(), "server", "session.interrupt", raw); err != nil {
					t.Fatalf("stop is refused while a switch waits: %v", err)
				}
			}
			r.setTurn(proto.StatusIdle)
			r.row(end)
			r.wantSent("m1>prepared-chat-1")
		})
	}
}

func TestQueuedSwitchFailureKeepsMessagesFromTheOldConnection(t *testing.T) {
	refused := &rpc.Error{Code: "bad_request", Message: "model is not available", Data: json.RawMessage(`{"delivered":"none"}`)}
	for name, fail := range map[string]func(*queuedSwitchRig){
		"computer offline": func(r *queuedSwitchRig) {
			r.f.answerNode("assistant.segment.check", func(string, json.RawMessage) (any, error) { return nil, apierr.ErrOffline })
		},
		"model unavailable": func(r *queuedSwitchRig) {
			r.f.answerNode("assistant.segment.prepare", func(string, json.RawMessage) (any, error) { return nil, refused })
		},
		"first turn refused": func(r *queuedSwitchRig) { r.refuse["prepared-chat"] = refused },
	} {
		t.Run(name, func(t *testing.T) {
			r := newQueuedSwitchRig(t)
			r.queue("op-1", "fallback", "new-model")
			r.send("m1")
			r.send("m2")
			fail(r)
			r.setTurn(proto.StatusIdle)
			r.until("the switch to fail", func() bool {
				r.awayForAnHour()
				st := r.state()
				return st.Waiting != nil && st.Waiting.Phase == "failed"
			})
			st := r.state()
			if st.Waiting.Error == "" || st.Waiting.Launcher != "fallback" {
				t.Fatalf("the failure has no reason: %+v", st.Waiting)
			}
			r.wantSent()
			m := r.undelivered()
			for _, id := range []string{"m1", "m2"} {
				if m[id].State != proto.UndeliveredFailed || m[id].Error == "" || m[id].Text != id+" words" {
					t.Fatalf("%s is not shown as unsent: %+v", id, m[id])
				}
			}
			code, feed := r.call(http.MethodGet, "feed?machine_id=server", "")
			if code != http.StatusOK || !strings.Contains(feed, "fallback") {
				t.Fatalf("the conversation does not say why: %d %s", code, feed)
			}
			// The owner sends one again: on the connection the conversation runs on, once.
			for range 2 {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, "/retry?machine_id=server", nil)
				if !r.s.logicalHistory().LogicalOwnerAction(rec, req, "busy-chat", "m1", true) || rec.Code != http.StatusOK {
					t.Fatalf("retry: %d %s", rec.Code, rec.Body)
				}
			}
			r.wantSent("m1>busy-chat")
			if code, raw := r.call(http.MethodDelete, "switch/op-1?machine_id=server", ""); code != http.StatusOK {
				t.Fatalf("dismiss: %d %s", code, raw)
			}
			if st := r.state(); st.Waiting != nil {
				t.Fatalf("a dismissed failure is still shown: %+v", st.Waiting)
			}
		})
	}
}

func (r *queuedSwitchRig) row(change func(*proto.Session)) { r.rowOf("busy-chat", change) }

func (r *queuedSwitchRig) rowOf(id string, change func(*proto.Session)) {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	for i := range r.f.sessions["server"] {
		if r.f.sessions["server"][i].SessionID == id {
			change(&r.f.sessions["server"][i])
		}
	}
}

func (r *queuedSwitchRig) wantWaiting(why string) {
	r.t.Helper()
	r.wantSent()
	if st := r.state(); st.Waiting == nil || st.Waiting.Phase != "queued" || len(conversationSwitchTestPreparations(r.conversationSwitchTestRig)) != 0 {
		r.t.Fatalf("%s: %+v", why, st.Waiting)
	}
}

// After a restart or a lost link nobody knows whether the turn still runs.
func TestQueuedSwitchWaitsForARealRow(t *testing.T) {
	r := newQueuedSwitchRig(t)
	r.queue("op-1", "fallback", "new-model")
	r.send("m1")
	r.row(func(s *proto.Session) { s.Status, s.State = proto.StatusUnknown, proto.StateUnknown })
	r.restart()
	r.wantWaiting("switched on a guess")
	r.setTurn(proto.StatusIdle)
	devices := newFleetDevs() // the manager's own row for a conversation its computer has not listed reads offline
	devices.add("server", "Server")
	r.s.devs = logicalTestDevices(devices, r.s)
	r.wantSent()
	if phase, _ := r.phase("op-1"); phase != "queued" {
		t.Fatalf("switched before the computer listed the conversation: %s", phase)
	}
	r.s.devs = nil
	r.wantSent("m1>prepared-chat-1")
}

func (r *queuedSwitchRig) restart() {
	r.s = withSettings(r.t, r.f, New(Options{Hub: r.f, Store: func() Store { return r.d }, Logf: testLogf(r.t)}))
}

// Messages the manager queued are held by the switch, so they cannot hold it. One the computer already took can.
func TestQueuedSwitchAndEarlierMessages(t *testing.T) {
	r := newQueuedSwitchRig(t)
	r.queue("op-1", "fallback", "new-model")
	r.send("m1")
	r.setTurn(proto.StatusIdle)
	r.row(func(s *proto.Session) { s.Queued = []string{"sent before"} })
	r.wantWaiting("switched over a message the old connection still has")
	r.row(func(s *proto.Session) { s.Queued = nil })
	r.s.relays.mu.Lock()
	r.s.relays.st.Queue = map[string][]relayMsg{"busy-chat": {{Text: "a task ended"}, {Text: "another task ended"}}}
	r.s.relays.mu.Unlock()
	r.until("the kept message", func() bool { return slices.Contains(r.deliveries(), "m1>prepared-chat-1") })
	if got := r.deliveries(); slices.ContainsFunc(got, func(s string) bool { return strings.HasSuffix(s, ">busy-chat") }) {
		t.Fatalf("a message reached the old connection: %v", got)
	}
}

// A usage-limit backup took the conversation and waits for its first message, which the queued switch keeps back.
func TestQueuedSwitchTakesOverAnUnusedBackup(t *testing.T) {
	r := newQueuedSwitchRig(t)
	backup := r.postSwitch(t, `{"conversation_ids":["fresh-chat"],"launcher":"other","model":"backup-model"}`)
	op := conversationSwitchTestItemFor(t, backup, "fresh-chat").OperationID
	if err := r.d.PutSetting(t.Context(), convswitch.SwitchesKey, r.firstTurnBook(backup.BatchID)); err != nil {
		t.Fatal(err)
	}
	active := func() bool {
		c, err := r.d.LogicalConversation(t.Context(), "server", "fresh-chat")
		return err == nil && c != nil && c.Switch != nil && c.Switch.OperationID == op && c.Switch.Phase == "active"
	}
	r.until("the backup to activate", active)
	r.rowOf("fresh-chat", func(s *proto.Session) { s.PendingInteractions = 1 }) // busy without a first message
	code, raw := conversationSwitchTestCall(t, r.s, http.MethodPost, "/api/v1/assistant/conversations/fresh-chat/switch", "",
		`{"source_machine_id":"server","operation_id":"op-1","expected_epoch":2,"machine_id":"server","launcher":"fallback","model":"new-model","queue":true}`)
	if code != http.StatusOK || !strings.Contains(string(raw), `"phase":"queued"`) {
		t.Fatalf("queue over a backup: %d %s", code, raw)
	}
	msg := json.RawMessage(`{"session_id":"fresh-chat","text":"first words","client_msg_id":"m1"}`)
	if _, _, err := r.s.logicalCall(t.Context(), "server", DeviceAssistantSend, msg); err != nil {
		t.Fatal(err)
	}
	r.rowOf("fresh-chat", func(s *proto.Session) { s.PendingInteractions = 0 })
	r.wantSent("m1>prepared-chat-2")
}

// awayForAnHour has the computer a switch waits for out of reach since long ago.
func (r *queuedSwitchRig) awayForAnHour() {
	state, _, err := r.s.convswitch().Load(r.t.Context())
	if err == nil && len(state.Batches) == 1 && state.Batches[0].Items[0].AwaySince != nil && state.Batches[0].Items[0].Outcome == convswitch.Queued {
		state.Batches[0].Items[0].AwaySince = new(time.Now().Add(-time.Hour))
		if err := r.d.PutSetting(r.t.Context(), convswitch.SwitchesKey, state); err != nil {
			r.t.Fatal(err)
		}
	}
}

// firstTurnBook is the saved switch book with batch id made one that waits for its first message.
func (r *queuedSwitchRig) firstTurnBook(id string) convswitch.ConversationSwitchState {
	r.t.Helper()
	state, _, err := r.s.convswitch().Load(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	for i := range state.Batches {
		state.Batches[i].FirstTurn = state.Batches[i].FirstTurn || state.Batches[i].ID == id
	}
	return state
}

// A later in-place pick, and an automatic switch, both leave the person's last choice standing.
func TestQueuedSwitchAndOtherChoices(t *testing.T) {
	r := newQueuedSwitchRig(t)
	r.queue("op-1", "fallback", "new-model")
	r.setTurn(proto.StatusIdle)
	if _, err := r.s.beginLogicalSwitch(t.Context(), "server", "busy-chat", logicalSwitchRequest{OperationID: "auto", ExpectedEpoch: 1, MachineID: "server", Launcher: "other"}); !isLogicalRefusal(err, "busy") {
		t.Fatalf("an automatic switch overtook the person's: %v", err)
	}
	r.setTurn(proto.StatusWorking)
	for _, method := range []string{"session.a2a.send", "session.a2a.wake"} { // a peer hears busy and tries again
		_, handled, err := r.s.logicalCall(t.Context(), "server", method, json.RawMessage(`{"session_id":"busy-chat","text":"hello"}`))
		if !handled || !isLogicalRefusal(err, "busy") {
			t.Fatalf("%s: handled=%t %v", method, handled, err)
		}
	}
	r.send("m1")
	if code, raw := r.call(http.MethodPut, "model", `{"launcher":"sub","model":"picked-later","machine_id":"server"}`); code != http.StatusOK {
		t.Fatalf("pick: %d %s", code, raw)
	}
	r.setTurn(proto.StatusIdle)
	r.wantSent("m1>busy-chat")
	if st := r.state(); st.Waiting != nil || st.Epoch != 1 {
		t.Fatalf("after the pick: %+v", st)
	}
}
