package convswitch

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/ports"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// ConversationHistory is what a conversation's switch asks of the logical history (logicalhistory.Component).
type ConversationHistory interface {
	SwitchMachine(ctx context.Context, machine, session string) (string, error)
	SwitchSource(ctx context.Context, st ports.LogicalConversationStore, machine, session string) (string, *db.LogicalConversation, error)
	LogicalBlockedInput(ctx context.Context, st ports.LogicalSwitchStore, c *db.LogicalConversation) *db.ConversationInput
	LogicalInputFailed(ctx context.Context, st ports.LogicalSwitchStore, machine, id, msg string)
	IsZeroTurnPreparedSegment(ctx context.Context, c *db.LogicalConversation, seg logwire.Segment) bool
}

// ConversationPorts are the root questions one conversation's switch asks.
type ConversationPorts = conversationPorts

type conversationPorts struct {
	AdoptSource        func(ctx context.Context, st ports.LogicalConversationStore, machine, id string, row proto.Session, known, offlineSource bool) (*db.LogicalConversation, error)
	AfterCancel        func(ctx context.Context, st ports.LogicalSwitchStore, machine, id string)
	ConfirmedVisitor   func(ctx context.Context, machine, id string) bool
	FleetOn            func() bool
	Models             func() *models.Component
	NodeSession        func(machine, id string) (proto.Session, bool, error)
	PublishSoon        func()
	RejectedNotice     func(ctx context.Context, c *db.LogicalConversation, op *db.ConversationSwitch, reason string)
	RoleRequired       func(ctx context.Context, machine, id string) (bool, error)
	SpecRequest        func(ctx context.Context, p LogicalSwitchRequest) (LogicalSwitchRequest, error)
	SupervisionRefusal func(ctx context.Context, machine string) error
	// Target is the engine launcher runs on machine, and whether it takes a supervision policy.
	Target func(ctx context.Context, machine, launcher string) (engine string, supervises bool, err error)
}

// Conversation is the part of ConversationSwitch that reads and settles the operations of one conversation, and admits
// a switch that has to wait. What starts a switch, or writes a pick, is the root's.
type Conversation struct {
	c       *Component
	st      ports.LogicalSwitchStore
	history ConversationHistory
	ask     conversationPorts
}

// Conversation binds the operations of single conversations to their store.
func (c *Component) Conversation(st ports.LogicalSwitchStore, history ConversationHistory, ask ConversationPorts) Conversation {
	return Conversation{c: c, st: st, history: history, ask: ask}
}

// Unreported asks the devices layer, whose rows still say that they only stand in for a conversation no computer has
// listed. One whose connection was prepared but never used is known to do nothing.
func (o Conversation) Unreported(ctx context.Context, machine, id string, c *db.LogicalConversation) bool {
	if !o.ask.FleetOn() {
		return false
	}
	row, ok, err := o.ask.NodeSession(machine, id)
	if err == nil && ok && !row.LogicalPlaceholder {
		return false
	}
	if c != nil {
		if a, ok := c.Active(); ok && o.history.IsZeroTurnPreparedSegment(ctx, c, a) {
			return false
		}
	}
	return true
}

func (o Conversation) Observe(ctx context.Context, k OperationKey) (Receipt, error) {
	m, id, operation, _ := k.Address()
	m, err := o.history.SwitchMachine(ctx, m, id)
	if err != nil {
		return Receipt{}, err
	}
	op, err := o.st.ConversationSwitch(ctx, m, id, operation)
	if err != nil {
		return Receipt{}, err
	}
	if op == nil {
		return k.RecoverPick(ctx, o.ask.Models())
	}
	var blocked *db.ConversationInput
	if k.NeedsInput(op.Phase) {
		c, err := o.st.LogicalConversation(ctx, m, id)
		if err != nil {
			return Receipt{}, err
		}
		blocked = o.history.LogicalBlockedInput(ctx, o.st, c)
	}
	var handoff json.RawMessage
	if k.NeedsSummary() {
		handoff, _, _ = o.st.ConversationPreparation(ctx, m, id, operation)
	}
	return HandoffReceipt(op, blocked, handoff), nil
}

func (o Conversation) CancelBeforeActivation(ctx context.Context, k OperationKey, reason string) (Receipt, error) {
	m, id, operation, epoch := k.Address()
	m, err := o.history.SwitchMachine(ctx, m, id)
	if err != nil {
		return Receipt{}, err
	}
	cancelled, err := o.st.CancelConversationSwitch(ctx, m, id, operation, epoch, reason)
	if errors.Is(err, db.ErrConversationSwitchBusy) {
		return Receipt{}, nil
	}
	if err != nil {
		return Receipt{}, err
	}
	if !cancelled {
		op, err := o.st.ConversationSwitch(ctx, m, id, operation)
		if err != nil {
			o.c.host.Logf("conversations_switch %s: cancel check: %v", operation, err)
			return Receipt{}, nil
		}
		if op == nil || op.Phase != "rejected" || op.Error != reason {
			return k.CancelLost(), nil
		}
	}
	o.ask.AfterCancel(ctx, o.st, m, id)
	return k.Accepted(""), nil
}

// AcceptIdle leaves the check for real input to the store, under the same row lock that accepts the operation.
func (o Conversation) AcceptIdle(ctx context.Context, k OperationKey) (Receipt, error) {
	m, id, operation, epoch := k.Address()
	m, err := o.history.SwitchMachine(ctx, m, id)
	if err != nil {
		return Receipt{}, err
	}
	accepted, err := o.st.AcceptIdleConversationSwitch(ctx, m, id, operation, epoch)
	if err != nil || !accepted {
		return Receipt{}, err
	}
	o.c.host.LogicalChanged()
	return k.Accepted(models.SwitchHandoff), nil
}

// CheckTarget checks that p's computer and launcher can take conversation id, and fills its config directory.
func (o Conversation) CheckTarget(ctx context.Context, machine, id string, p LogicalSwitchRequest) (LogicalSwitchRequest, error) {
	engine, supervises, err := o.ask.Target(ctx, p.MachineID, p.Launcher)
	if err != nil {
		return p, err
	}
	m := o.ask.Models()
	if health, bad := UnusableForSwitchStart(ctx, m, p.MachineID, p.Launcher); bad {
		return p, UnhealthyTargetRefusal(ctx, m, p.MachineID, p.Launcher, health)
	}
	p.ConfigDir, err = m.SwitchConfigDir(ctx, engine, p.ConfigDir)
	if err != nil {
		return p, err
	}
	role, err := o.ask.RoleRequired(ctx, machine, id)
	if err != nil {
		return p, err
	}
	if (role || p.AllowOfflineSource) && !supervises {
		return p, o.ask.SupervisionRefusal(ctx, p.MachineID)
	}
	return p, nil
}

// Admit adopts the conversation at once: a message sent while the switch waits then has a durable queue to wait in.
func (o Conversation) Admit(ctx context.Context, machine, id string, p LogicalSwitchRequest) (string, LogicalSwitchRequest, error) {
	h := o.c.host
	if !o.c.SegmentsEnabled(ctx) {
		return "", p, h.Refusal(ctx, "disabled")
	}
	machine, c, err := o.history.SwitchSource(ctx, o.st, machine, id)
	if err != nil {
		return "", p, err
	}
	if p, err = o.ask.SpecRequest(ctx, p); err != nil {
		return "", p, err
	}
	row, known := h.Session(ctx, machine, id)
	if p.MachineID == "" || p.Launcher == "" || !known || !row.Assistant || row.PaneID != "" {
		return "", p, h.Refusal(ctx, "unavailable")
	}
	if o.ask.ConfirmedVisitor(ctx, machine, id) {
		return "", p, h.Refusal(ctx, ReasonVisitorSession)
	}
	if p, err = o.CheckTarget(ctx, machine, id, p); err != nil {
		return "", p, err
	}
	if c == nil {
		if _, err = o.ask.AdoptSource(ctx, o.st, machine, id, row, known, false); err != nil {
			return "", p, err
		}
		h.LogicalChanged()
	}
	return machine, p, nil
}

// Withhold ends the wait of every message kept for a queued switch that failed: each shows as not sent, with Retry.
func (o Conversation) Withhold(ctx context.Context, k OperationKey, p LogicalSwitchRequest, reason string) error {
	m, id, operation, epoch := k.Address()
	if root, err := o.history.SwitchMachine(ctx, m, id); err == nil {
		m = root
	}
	store, ok := o.st.(interface {
		WithholdConversationInputs(ctx context.Context, machine, session string) ([]string, error)
	})
	if !ok {
		return o.c.host.Refusal(ctx, "unavailable")
	}
	kept, err := store.WithholdConversationInputs(ctx, m, id)
	if err != nil {
		return err
	}
	for _, msg := range kept {
		o.history.LogicalInputFailed(ctx, o.st, m, id, msg)
	}
	// A switch that began says itself why it was undone; one that never began has nobody else to say it.
	if op, err := o.st.ConversationSwitch(ctx, m, id, operation); err == nil && op == nil {
		if c, err := o.st.LogicalConversation(ctx, m, id); err == nil && c != nil && !c.Deleted {
			request, _ := json.Marshal(p)
			o.ask.RejectedNotice(ctx, c, &db.ConversationSwitch{OperationID: operation, ExpectedEpoch: epoch, Request: request}, reason)
		}
	}
	o.c.host.LogicalChanged()
	o.ask.PublishSoon()
	return nil
}

// WithholdLate ends the wait of a claimed input that was queued in the instant its switch failed: it was meant for the
// other connection. It reports whether it did.
func (o Conversation) WithholdLate(ctx context.Context, c *db.LogicalConversation, input db.ConversationInput) (bool, error) {
	if c.Switch != nil {
		return false, nil
	}
	failed, err := o.c.QueuedFailed(ctx, KeptForSwitch(input.Payload))
	if err != nil || !failed {
		return false, err
	}
	store, ok := o.st.(interface {
		ResolveClaimedConversationDelivery(ctx context.Context, machine, session string, epoch int64, input db.ConversationInput, operation, outcome string) error
	})
	if !ok {
		return false, o.c.host.Refusal(ctx, "unavailable")
	}
	if err := store.ResolveClaimedConversationDelivery(ctx, c.MachineID, c.SessionID, c.Epoch, input, "", db.ConversationDeliverySwitchFailed); err != nil {
		return false, err
	}
	o.history.LogicalInputFailed(ctx, o.st, c.MachineID, c.SessionID, input.ClientMsgID)
	o.c.host.HistoryWake()
	return true, nil
}
