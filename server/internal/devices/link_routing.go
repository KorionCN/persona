package devices

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/linkroutingwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// Cross-machine link routing configuration (docs/...; PR1). The devices manager is the only writer of the
// link_routing.v1 settings row; the hub only relays the two routes. Rules name machines and opaque browser/profile ids
// discovered on a node, never local paths. The web client evaluates the rules; the server validates and persists them.
const (
	linkRoutingConfigKey = "link_routing.v1"
	linkRoutingVersion   = 1

	maxLinkRoutingRules   = 100
	maxLinkRoutingHostLen = 256
	maxLinkRoutingIDLen   = 128
	maxLinkRoutingRuleID  = 64
)

var (
	errLinkRoutingInvalid = errors.New("invalid link routing configuration")
	errLinkRoutingStale   = errors.New("link routing revision is stale")
	errLinkRoutingNoStore = errors.New("link routing settings are unavailable")
)

// linkRoutingBook is the process-local read-through cache of the single settings row. The mutex makes the
// revision compare-and-set atomic within this manager; the settings row itself is the durable record.
type linkRoutingBook struct {
	mu     sync.Mutex
	loaded bool
	cfg    linkroutingwire.LinkRoutingConfig
}

func defaultLinkRoutingConfig() linkroutingwire.LinkRoutingConfig {
	return linkroutingwire.LinkRoutingConfig{
		Version:       linkRoutingVersion,
		Revision:      0,
		DefaultAction: linkroutingwire.LinkRoutingDefaultChoiceOpenLocal,
		Rules:         []linkroutingwire.LinkRoutingRule{},
	}
}

// loadLocked reads the stored config, falling back to the default when the key is absent. The caller holds b.mu.
func (b *linkRoutingBook) loadLocked(ctx context.Context, store Store) (linkroutingwire.LinkRoutingConfig, error) {
	if b.loaded {
		return b.cfg, nil
	}
	cfg := defaultLinkRoutingConfig()
	if store != nil {
		var stored linkroutingwire.LinkRoutingConfig
		found, err := store.Setting(ctx, linkRoutingConfigKey, &stored)
		if err != nil {
			return cfg, err
		}
		if found {
			cfg = normalizeStoredLinkRouting(stored)
		}
	}
	b.cfg = cfg
	b.loaded = true
	return cfg, nil
}

// normalizeStoredLinkRouting repairs a value hand-edited in the settings table: unknown enums and nil rules fall back
// to safe defaults so an older/newer row never blocks reads.
func normalizeStoredLinkRouting(in linkroutingwire.LinkRoutingConfig) linkroutingwire.LinkRoutingConfig {
	out := defaultLinkRoutingConfig()
	if in.Version > 0 {
		out.Version = in.Version
	}
	if in.Revision >= 0 {
		out.Revision = in.Revision
	}
	if in.DefaultAction.Valid() {
		out.DefaultAction = in.DefaultAction
	}
	if in.Rules != nil {
		out.Rules = in.Rules
	}
	return out
}

func (d *Devices) linkRoutingConfig(ctx context.Context) (linkroutingwire.LinkRoutingConfig, error) {
	b := &d.linkRouting
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.loadLocked(ctx, d.opts.Store)
}

func (d *Devices) putLinkRoutingConfig(ctx context.Context, in linkroutingwire.LinkRoutingConfigInput) (linkroutingwire.LinkRoutingConfig, error) {
	if d.opts.Store == nil {
		return linkroutingwire.LinkRoutingConfig{}, errLinkRoutingNoStore
	}
	b := &d.linkRouting
	b.mu.Lock()
	defer b.mu.Unlock()
	current, err := b.loadLocked(ctx, d.opts.Store)
	if err != nil {
		return linkroutingwire.LinkRoutingConfig{}, err
	}
	if in.Revision != current.Revision {
		return current, errLinkRoutingStale
	}
	next, err := validateLinkRoutingInput(in)
	if err != nil {
		return linkroutingwire.LinkRoutingConfig{}, err
	}
	next.Revision = current.Revision + 1
	next.Version = linkRoutingVersion
	if err := d.opts.Store.PutSetting(ctx, linkRoutingConfigKey, next); err != nil {
		return linkroutingwire.LinkRoutingConfig{}, err
	}
	b.cfg = next
	return next, nil
}

// validateLinkRoutingInput checks the owner's PUT body and returns the canonical config (revision left untouched).
func validateLinkRoutingInput(in linkroutingwire.LinkRoutingConfigInput) (linkroutingwire.LinkRoutingConfig, error) {
	if !in.DefaultAction.Valid() {
		return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: default_action must be one of %s", errLinkRoutingInvalid, defaultActionNames())
	}
	if len(in.Rules) > maxLinkRoutingRules {
		return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: at most %d rules", errLinkRoutingInvalid, maxLinkRoutingRules)
	}
	rules := make([]linkroutingwire.LinkRoutingRule, 0, len(in.Rules))
	seen := map[string]bool{}
	for i, r := range in.Rules {
		if !r.Action.Valid() {
			return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d action is invalid", errLinkRoutingInvalid, i)
		}
		if r.Priority < -10000 || r.Priority > 10000 {
			return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d priority out of range", errLinkRoutingInvalid, i)
		}
		if r.Port != 0 && (r.Port < 1 || r.Port > 65535) {
			return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d port out of range", errLinkRoutingInvalid, i)
		}
		if err := validateRoutingScopeID("source_machine_id", string(r.SourceMachineID)); err != nil {
			return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d %v", errLinkRoutingInvalid, i, err)
		}
		if err := validateRoutingScopeID("session_id", string(r.SessionID)); err != nil {
			return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d %v", errLinkRoutingInvalid, i, err)
		}
		if r.SessionID != "" && r.SourceMachineID == "" {
			return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d session_id requires source_machine_id", errLinkRoutingInvalid, i)
		}
		if r.HostPattern != "" {
			if utf8.RuneCountInString(r.HostPattern) > maxLinkRoutingHostLen {
				return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d host_pattern is too long", errLinkRoutingInvalid, i)
			}
			if hasControl(r.HostPattern) {
				return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d host_pattern contains control characters", errLinkRoutingInvalid, i)
			}
			// The web matcher is case-insensitive; compile the same semantics server-side.
			pattern := r.HostPattern
			if !strings.HasPrefix(pattern, "(?i)") {
				pattern = "(?i)" + pattern
			}
			if _, err := regexp.Compile(pattern); err != nil {
				return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d host_pattern is not a valid RE2 expression: %v", errLinkRoutingInvalid, i, err)
			}
		}
		if err := validateOpaqueBrowserID("browser_id", r.BrowserID); err != nil {
			return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d %v", errLinkRoutingInvalid, i, err)
		}
		if err := validateOpaqueBrowserID("profile_id", r.ProfileID); err != nil {
			return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d %v", errLinkRoutingInvalid, i, err)
		}
		if r.Action == linkroutingwire.LinkRoutingRuleKindOpenMachine {
			if r.TargetMachineID == "" {
				return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d open_machine requires target_machine_id", errLinkRoutingInvalid, i)
			}
		}
		if err := validateRoutingScopeID("target_machine_id", string(r.TargetMachineID)); err != nil {
			return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d %v", errLinkRoutingInvalid, i, err)
		}
		id := string(r.ID)
		if id == "" {
			id = newLinkRoutingRuleID()
		} else if err := validateLinkRoutingRuleID(id); err != nil {
			return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: rule %d %v", errLinkRoutingInvalid, i, err)
		}
		if seen[id] {
			return linkroutingwire.LinkRoutingConfig{}, fmt.Errorf("%w: duplicate rule id %q", errLinkRoutingInvalid, id)
		}
		seen[id] = true
		rules = append(rules, linkroutingwire.LinkRoutingRule{
			ID:                  linkroutingwire.LinkRoutingRuleID(id),
			Priority:            r.Priority,
			SourceMachineID:     r.SourceMachineID,
			SessionID:           r.SessionID,
			HostPattern:         r.HostPattern,
			Port:                r.Port,
			Action:              r.Action,
			TargetMachineID:     r.TargetMachineID,
			BrowserID:           r.BrowserID,
			ProfileID:           r.ProfileID,
			AllowPrivateNetwork: r.AllowPrivateNetwork,
		})
	}
	return linkroutingwire.LinkRoutingConfig{
		Version:       linkRoutingVersion,
		DefaultAction: in.DefaultAction,
		Rules:         rules,
	}, nil
}

func validateRoutingScopeID(field, v string) error {
	if v == "" {
		return nil
	}
	if !utf8.ValidString(v) {
		return fmt.Errorf("%s is not valid UTF-8", field)
	}
	if len(v) > maxLinkRoutingIDLen {
		return fmt.Errorf("%s is too long", field)
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return fmt.Errorf("%s contains whitespace or control characters", field)
		}
	}
	return nil
}

// validateLinkRoutingRuleID keeps a client-supplied rule id bounded and free of whitespace/control characters,
// matching the opaque-id convention used by ids.schema (which imposes no pattern).
func validateLinkRoutingRuleID(id string) error {
	if !utf8.ValidString(id) {
		return fmt.Errorf("id is not valid UTF-8")
	}
	if len(id) > maxLinkRoutingRuleID {
		return fmt.Errorf("id is too long")
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return fmt.Errorf("id contains whitespace or control characters")
		}
	}
	return nil
}

// validateOpaqueBrowserID keeps browser/profile references opaque: bounded, control- and path-free. The node rejects
// anything not present in its discovered whitelist regardless of what is stored here.
func validateOpaqueBrowserID(field, v string) error {
	if v == "" {
		return nil
	}
	if len(v) > maxLinkRoutingIDLen || hasControl(v) || strings.ContainsAny(v, `/\`) {
		return fmt.Errorf("%s is invalid", field)
	}
	return nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func defaultActionNames() string {
	names := make([]string, 0, len(linkroutingwire.LinkRoutingDefaultChoices))
	for _, a := range linkroutingwire.LinkRoutingDefaultChoices {
		names = append(names, string(a))
	}
	return strings.Join(names, ", ")
}

func newLinkRoutingRuleID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "rule_" + fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return "rule_" + hex.EncodeToString(b[:])
}

// linkRoutingRoutes registers the owner-wide config routes on the manager mux.
func (d *Devices) linkRoutingRoutes(mux *http.ServeMux) {
	mux.HandleFunc(devicewire.LinkRoutingConfigGetRoute, d.getLinkRoutingConfig)
	mux.HandleFunc(devicewire.LinkRoutingConfigPutRoute, d.handlePutLinkRoutingConfig)
}

func (d *Devices) getLinkRoutingConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := d.linkRoutingConfig(r.Context())
	if err != nil {
		d.logf("link routing config read: %v", err)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, cfg)
}

func (d *Devices) handlePutLinkRoutingConfig(w http.ResponseWriter, r *http.Request) {
	if !fullRole(r) {
		writeErrCode(w, http.StatusForbidden, "forbidden", errors.New("only a signed-in full device can change link routing rules"))
		return
	}
	if d.opts.Store == nil {
		writeErrCode(w, http.StatusServiceUnavailable, "unavailable", errLinkRoutingNoStore)
		return
	}
	var in linkroutingwire.LinkRoutingConfigInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	if err := dec.Decode(&in); err != nil {
		writeErrCode(w, http.StatusBadRequest, "link_routing_invalid", fmt.Errorf("bad body: %w", err))
		return
	}
	cfg, err := d.putLinkRoutingConfig(r.Context(), in)
	switch {
	case errors.Is(err, errLinkRoutingStale):
		writeErrCode(w, http.StatusConflict, "revision_conflict", err)
		return
	case errors.Is(err, errLinkRoutingInvalid):
		writeErrCode(w, http.StatusBadRequest, "link_routing_invalid", err)
		return
	case err != nil:
		d.logf("link routing config write: %v", err)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Keep the event type as a call-site string literal: hub bus_broadcast_test.go inventories manager
	// event types by reading the broadcast call's source AST.
	d.broadcast(proto.AgentPreferenceEvent{Type: "link_routing.changed"})
	writeJSON(w, cfg)
}
