package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/curate"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/entry"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/ledger"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/model"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/overview"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/portrait"
	"github.com/nwverse/persona-extensions/extensions/enkeep-memory/internal/store"
)

func domainRelabelCmd(args []string) error { return runDomainRelabelCommand(args, os.Stdout, nil) }

func runDomainRelabelCommand(args []string, out io.Writer, injectedModel model.Model) error {
	if out == nil {
		out = io.Discard
	}
	fs := flag.NewFlagSet("relabel-domain", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	stateDir := fs.String("state", "", "state directory holding state.json")
	dryRun := fs.Bool("dry-run", false, "preview without modifying state.json or cold segments")
	apply := fs.Bool("apply", false, "apply domain relabeling after saving mapping file")
	applyMapping := fs.String("apply-mapping", "", "apply a pre-computed locked mapping file without invoking any model")
	rollback := fs.String("rollback", "", "restore hot+cold domains/categories/version from a mapping file")
	mapOut := fs.String("map-out", "", "path to write reversible mapping file (0600)")
	cachePath := fs.String("cache", "", "content-hash JSONL model review cache file (0600)")
	includeCold := fs.Bool("include-cold", true, "also scan and relabel cold tier entries")
	direction := fs.String("direction", "both", "relabel direction: both | work2life | dirty2work")
	hotFacetsRaw := fs.String("facets", "", "comma-separated hot direction-1 facets (default: 6 non-tools facets; 'all' for all 7)")
	coldFacetsRaw := fs.String("cold-facets", "", "comma-separated cold direction-1 facets (default: same as -facets)")
	spaceDomRaw := fs.String("space-domains", "", "comma-separated explicit space=domain pairs")
	onlyIDsFile := fs.String("only-ids", "", "optional JSON/line file of entry IDs to restrict evaluation scope")
	skipIDsFile := fs.String("skip-ids", "", "optional JSON/line file of entry IDs to exclude (e.g. holdout set)")
	batchSize := fs.Int("batch-size", 40, "items per model review batch")
	concurrency := fs.Int("concurrency", 2, "max concurrent model calls (capped at 2)")
	rpm := fs.Int("rpm", 10, "max model calls per 60s window (capped at 10)")
	limit := fs.Int("limit", 0, "max model review candidates (0: all)")
	effort := fs.String("effort", "low", "reasoning effort passed to model launcher")
	markComplete := fs.Bool("mark-complete", false, "stamp state.domain_relabel_version=1 on apply")
	modelDir := fs.String("model-dir", "", "file-answer model directory for offline tests")
	modelCmd := fs.String("model-cmd", "", "local launcher command (e.g. 'claude') to invoke gateway model")
	modelName := fs.String("model", "gemini-4-neon", "expected gateway model name (verified against response modelUsage)")
	probe := fs.Bool("probe", false, "send one content-free probe to -model-cmd and verify returned model name")
	asJSON := fs.Bool("json", false, "emit content-free JSON summary")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *probe {
		cmdName := strings.TrimSpace(*modelCmd)
		if cmdName == "" {
			cmdName = "claude"
		}
		m := &claudeGatewayModel{Command: cmdName, Model: strings.TrimSpace(*modelName), Effort: strings.TrimSpace(*effort)}
		resp, err := m.Complete(context.Background(), model.Request{
			Step:   "probe",
			System: `Output ONLY raw JSON {"ok":true,"echo":"probe"}, no markdown and no tools.`,
			User:   `{"ping":"probe"}`,
		})
		if err != nil {
			return err
		}
		b, _ := json.Marshal(map[string]any{"probe": true, "verified_model": resp.Model, "in_tokens": resp.InTokens, "out_tokens": resp.OutTokens})
		_, err = fmt.Fprintln(out, string(b))
		return err
	}

	if strings.TrimSpace(*stateDir) == "" {
		return errors.New("-state is required")
	}

	if strings.TrimSpace(*rollback) != "" {
		lock, err := acquireServeExclusiveLock(*stateDir)
		if err != nil {
			return fmt.Errorf("relabel-domain rollback lock: %w", err)
		}
		defer releaseServeLock(lock)
		mapping, err := curate.ReadDomainRelabelMapping(*rollback)
		if err != nil {
			return err
		}
		st, err := store.OpenWithOptions(*stateDir, store.OpenOptions{LazyLedgers: true})
		if err != nil {
			return err
		}
		hotR, coldR, changed, err := curate.RollbackStoreDomainRelabel(st, mapping)
		if err != nil {
			return err
		}
		if *asJSON {
			b, _ := json.Marshal(map[string]any{
				"rollback": true, "hot_restored": hotR, "cold_restored": coldR,
				"changed": changed, "relabel_version": st.S.DomainRelabelVersion,
			})
			_, err = fmt.Fprintln(out, string(b))
			return err
		}
		_, err = fmt.Fprintf(out, "relabel-domain rollback: hot_restored=%d cold_restored=%d changed=%t relabel_version=%d\n",
			hotR, coldR, changed, st.S.DomainRelabelVersion)
		return err
	}

	if strings.TrimSpace(*applyMapping) != "" {
		if !*dryRun {
			lock, err := acquireServeExclusiveLock(*stateDir)
			if err != nil {
				return fmt.Errorf("relabel-domain apply-mapping lock: %w", err)
			}
			defer releaseServeLock(lock)
		}
		mapping, err := curate.ReadDomainRelabelMapping(*applyMapping)
		if err != nil {
			return err
		}
		st, err := store.OpenWithOptions(*stateDir, store.OpenOptions{LazyLedgers: true})
		if err != nil {
			return err
		}
		rep, err := curate.ApplyDomainRelabelMapping(st, mapping, *dryRun)
		if err != nil {
			return err
		}
		rep.MappingPath = *applyMapping
		return emitDomainRelabelReport(out, rep, *asJSON)
	}

	willWrite := *apply && !*dryRun
	caller := injectedModel
	if caller == nil {
		if strings.TrimSpace(*modelDir) != "" {
			if willWrite {
				caller = model.File{Dir: *modelDir}
			} else {
				caller = ruleBackfillReadOnlyFileModel{dir: *modelDir}
			}
		} else if strings.TrimSpace(*modelCmd) != "" {
			caller = &claudeGatewayModel{
				Command: strings.TrimSpace(*modelCmd),
				Model:   strings.TrimSpace(*modelName),
				Effort:  strings.TrimSpace(*effort),
			}
		}
	}

	explicit := map[string]string{}
	for _, tok := range strings.Split(*spaceDomRaw, ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(tok), "="); ok && strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			explicit[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	hotFacets, err := parseFacetList(*hotFacetsRaw)
	if err != nil {
		return err
	}
	coldFacets, err := parseFacetList(*coldFacetsRaw)
	if err != nil {
		return err
	}
	onlyIDs, err := loadIDFilterFile(*onlyIDsFile)
	if err != nil {
		return fmt.Errorf("-only-ids: %w", err)
	}
	skipIDs, err := loadIDFilterFile(*skipIDsFile)
	if err != nil {
		return fmt.Errorf("-skip-ids: %w", err)
	}

	opts := curate.DomainRelabelOptions{
		DryRun:               !willWrite,
		IncludeCold:          *includeCold,
		Direction:            *direction,
		HotFacets:            hotFacets,
		ColdFacets:           coldFacets,
		ExplicitSpaceDomains: explicit,
		DerivedBackingIDs:    collectDerivedBackingIDs(*stateDir),
		OnlyIDs:              onlyIDs,
		SkipIDs:              skipIDs,
		BatchSize:            *batchSize,
		Concurrency:          *concurrency,
		RPM:                  *rpm,
		Limit:                *limit,
		Effort:               *effort,
		MarkComplete:         *markComplete || (willWrite && caller != nil && *limit == 0 && len(onlyIDs) == 0),
		MappingPath:          *mapOut,
		CachePath:            *cachePath,
		Model:                caller,
	}

	if willWrite {
		lock, err := acquireServeExclusiveLock(*stateDir)
		if err != nil {
			return fmt.Errorf("relabel-domain apply lock: %w", err)
		}
		defer releaseServeLock(lock)
		if opts.MappingPath == "" {
			opts.MappingPath = filepath.Join(*stateDir, "backups", "domain-relabel-"+time.Now().UTC().Format("20060102T150405Z")+".json")
		}
		if opts.CachePath == "" && caller != nil {
			opts.CachePath = filepath.Join(*stateDir, "domain-relabel-cache.jsonl")
		}
	}

	st, err := store.OpenWithOptions(*stateDir, store.OpenOptions{LazyLedgers: true})
	if err != nil {
		return err
	}
	rep, _, err := curate.RelabelStoreDomains(context.Background(), st, opts)
	if err != nil {
		return err
	}
	return emitDomainRelabelReport(out, rep, *asJSON)
}

func emitDomainRelabelReport(out io.Writer, rep curate.DomainRelabelReport, asJSON bool) error {
	if asJSON {
		b, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(b))
		return err
	}
	_, err := fmt.Fprintf(out, "relabel-domain: dry_run=%t hot=%d cold=%d cand=%d(d1=%d,d2=%d) cache=%d batches=%d changes=%d(hot=%d,cold=%d,w2l=%d,w2h=%d,d2w=%d,re=%d) uncertain=%d applied=%t mapping=%s\n",
		rep.DryRun, rep.ScannedHot, rep.ScannedCold, rep.ModelCandidates, rep.Dir1Candidates, rep.Dir2Candidates,
		rep.ModelCacheHits, rep.ModelBatches, rep.TotalChanges, rep.HotChanges, rep.ColdChanges,
		rep.WorkToLife, rep.WorkToHealth, rep.DirtyToWork, rep.Reclassified, rep.UncertainCount, rep.Applied, rep.MappingPath)
	return err
}

func parseFacetList(raw string) ([]entry.Facet, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if strings.EqualFold(raw, "all") {
		return append([]entry.Facet(nil), entry.Facets...), nil
	}
	var out []entry.Facet
	for _, tok := range strings.Split(raw, ",") {
		f := entry.Facet(strings.ToLower(strings.TrimSpace(tok)))
		if f == "" {
			continue
		}
		if !f.Valid() {
			return nil, fmt.Errorf("unknown facet %q", tok)
		}
		out = append(out, f)
	}
	return out, nil
}

func loadIDFilterFile(path string) (map[string]bool, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	var obj struct {
		IDs []string `json:"ids"`
	}
	if json.Unmarshal(raw, &obj) == nil && len(obj.IDs) > 0 {
		for _, id := range obj.IDs {
			if id = strings.TrimSpace(id); id != "" {
				out[id] = true
			}
		}
		return out, nil
	}
	var arr []string
	if json.Unmarshal(raw, &arr) == nil && len(arr) > 0 {
		for _, id := range arr {
			if id = strings.TrimSpace(id); id != "" {
				out[id] = true
			}
		}
		return out, nil
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if id := strings.TrimSpace(line); id != "" {
			out[id] = true
		}
	}
	return out, nil
}

func collectDerivedBackingIDs(dir string) map[string]bool {
	out := map[string]bool{}
	add := func(ids []string) {
		for _, raw := range ids {
			if id := entry.BaseEntryID(raw); id != "" && !strings.HasPrefix(id, "syn:") {
				out[id] = true
			}
		}
	}
	if ls, err := ledger.LoadState(dir); err == nil && ls != nil {
		for _, r := range ls.Rules {
			if r != nil && r.Active() {
				add(r.EvidenceIDs)
				add(r.BoundClasses)
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, overview.File)); err == nil {
		var ov overview.State
		if json.Unmarshal(raw, &ov) == nil {
			for _, p := range ov.Patterns {
				if p != nil && (p.Lifecycle == overview.Core || p.Lifecycle == overview.Scoped) {
					add(p.EvidenceIDs)
					add(p.CoveredIDs)
				}
			}
		}
	}
	if p, err := portrait.LoadExisting(dir); err == nil && p != nil {
		for _, cl := range p.AllClaims() {
			if cl.Status == entry.PortraitStatusConfirmed {
				add(cl.EvidenceIDs)
			}
		}
	}
	return out
}

// claudeGatewayModel invokes the local managed launcher CLI (e.g. claude -p --model gemini-4-neon)
// without ever reading or printing credentials, verifies returned modelUsage strictly matches Model,
// and applies bounded exponential backoff on rate limits / transient failures.
type claudeGatewayModel struct {
	Command string
	Model   string
	Effort  string
	Timeout time.Duration
}

type claudeGatewayOut struct {
	IsError          bool                       `json:"is_error"`
	Subtype          string                     `json:"subtype"`
	Result           string                     `json:"result"`
	StructuredOutput json.RawMessage            `json:"structured_output"`
	ModelUsage       map[string]json.RawMessage `json:"modelUsage"`
	Usage            struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

func (c *claudeGatewayModel) Complete(ctx context.Context, r model.Request) (model.Response, error) {
	backoffs := []time.Duration{15 * time.Second, 30 * time.Second, 60 * time.Second, 120 * time.Second}
	var lastErr error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		resp, err := c.runOnce(ctx, r)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if ctx.Err() != nil || strings.Contains(err.Error(), "model mismatch") || attempt == len(backoffs) {
			break
		}
		select {
		case <-ctx.Done():
			return model.Response{}, ctx.Err()
		case <-time.After(backoffs[attempt]):
		}
	}
	return model.Response{}, lastErr
}

func (c *claudeGatewayModel) runOnce(ctx context.Context, r model.Request) (model.Response, error) {
	cmd := c.Command
	if cmd == "" {
		cmd = "claude"
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 4 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"-p"}
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	eff := strings.TrimSpace(r.Effort)
	if eff == "" {
		eff = strings.TrimSpace(c.Effort)
	}
	if eff != "" {
		args = append(args, "--effort", eff)
	}
	args = append(args,
		"--system-prompt", r.System,
		"--tools", "",
		"--strict-mcp-config",
		"--no-session-persistence",
		"--output-format", "stream-json",
		"--verbose",
	)
	wd, err := os.MkdirTemp("", "enkeep-relabel-")
	if err != nil {
		return model.Response{}, err
	}
	defer os.RemoveAll(wd)

	x := exec.CommandContext(ctx, cmd, args...)
	x.Dir = wd
	x.Stdin = strings.NewReader(r.User)
	var stderr bytes.Buffer
	x.Stderr = &stderr
	stdoutPipe, err := x.StdoutPipe()
	if err != nil {
		return model.Response{}, err
	}
	if err := x.Start(); err != nil {
		return model.Response{}, fmt.Errorf("%s (%s): start: %w", cmd, r.Step, err)
	}

	var out claudeGatewayOut
	gotResult := false
	sc := bufio.NewScanner(stdoutPipe)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var evt struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(line), &evt) == nil && evt.Type == "result" {
			if err := json.Unmarshal([]byte(line), &out); err != nil {
				_ = x.Process.Kill()
				_ = x.Wait()
				return model.Response{}, fmt.Errorf("%s (%s): parse result event: %w", cmd, r.Step, err)
			}
			gotResult = true
			// Terminate launcher cleanly right after receiving the final result event to avoid idle teardown delay.
			_ = x.Process.Signal(syscall.SIGTERM)
			break
		}
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- x.Wait() }()
	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-time.After(3 * time.Second):
		_ = x.Process.Kill()
		waitErr = <-waitCh
	}
	if !gotResult {
		return model.Response{}, fmt.Errorf("%s (%s): no result event (wait=%v): %s", cmd, r.Step, waitErr, clipTail(stderr.String(), 300))
	}
	if out.IsError {
		return model.Response{}, fmt.Errorf("%s (%s): %s %s", cmd, r.Step, out.Subtype, clipTail(out.Result, 300))
	}
	models := make([]string, 0, len(out.ModelUsage))
	for k := range out.ModelUsage {
		models = append(models, k)
	}
	sort.Strings(models)
	if c.Model != "" && (len(models) != 1 || models[0] != c.Model) {
		return model.Response{}, fmt.Errorf("%s (%s): model mismatch: expected [%s], got %v", cmd, r.Step, c.Model, models)
	}

	text := strings.TrimSpace(out.Result)
	if len(out.StructuredOutput) > 0 && string(out.StructuredOutput) != "null" {
		var v any
		if err := json.Unmarshal(out.StructuredOutput, &v); err != nil {
			return model.Response{}, fmt.Errorf("%s (%s): structured_output: %w", cmd, r.Step, err)
		}
		b, _ := json.Marshal(v)
		text = string(b)
	}
	if text == "" {
		return model.Response{}, fmt.Errorf("%s (%s): empty answer", cmd, r.Step)
	}
	return model.Response{
		Text:      text,
		Model:     strings.Join(models, ","),
		InTokens:  out.Usage.InputTokens,
		OutTokens: out.Usage.OutputTokens,
	}, nil
}

func clipTail(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return "…" + string(r[len(r)-n:])
	}
	return s
}
