// Command kimi-relay connects a loopback Persona hub to an authenticated
// outbound Kimi relay. It runs as a Persona process extension or, with
// --config, as a standalone agent using a private JSON configuration file.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nwverse/persona/sdk/go/ext"
)

//go:embed persona-extension.json
var authorManifest []byte

var manifest = packagedManifest(authorManifest)

func packagedManifest(raw []byte) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		panic("invalid embedded persona-extension.json")
	}
	out, err := json.Marshal(fields)
	if err != nil {
		panic("cannot marshal packaged manifest")
	}
	return out
}

func program() ext.Program {
	var m struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	}
	_ = json.Unmarshal(manifest, &m)
	return ext.Program{
		ID: m.ID, Version: m.Version, Manifest: manifest,
		Init: func(ctx context.Context, in *ext.Init, _ *ext.Hub) (map[string]any, error) {
			var cfg Config
			if err := in.Config(&cfg); err != nil {
				return nil, err
			}
			cfg.Channel = in.Secrets["channel"]
			cfg.AgentToken = in.Secrets["agent_token"]
			cfg.ClientToken = in.Secrets["client_token"]
			cfg.AccessID = in.Secrets["access_id"]
			cfg.AccessSecret = in.Secrets["access_secret"]
			agent, err := newAgent(cfg)
			if err != nil {
				return nil, err
			}
			go agent.Run(ctx)
			return nil, nil
		},
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] != "manifest" {
		runStandalone(os.Args[1:])
		return
	}
	ext.Main(program())
}

func runStandalone(args []string) {
	flags := flag.NewFlagSet("kimi-relay", flag.ExitOnError)
	pair := flags.Bool("pair", false, "serve a one-time pairing exchange from private stdin")
	path := flags.String("config", "", "private JSON configuration file (mode 0600)")
	_ = flags.Parse(args)
	if *path == "" {
		flags.Usage()
		os.Exit(2)
	}
	cfg, err := readPrivateConfig(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kimi-relay: invalid private configuration")
		os.Exit(2)
	}
	agent, err := newAgent(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kimi-relay: invalid relay configuration")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *pair {
		if err := agent.pair(ctx, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "kimi-relay: pairing exchange unavailable")
			os.Exit(1)
		}
		return
	}
	agent.Run(ctx)
}

func readPrivateConfig(path string) (Config, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return Config{}, errors.New("configuration must be a private regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return Config{}, errors.New("configuration cannot be read")
	}
	defer file.Close()
	var cfg Config
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, errors.New("configuration is invalid")
	}
	return cfg, nil
}

// Config contains only private configuration. It must never be logged.
type Config struct {
	BackendURL   string `json:"backend_url"`
	TargetURL    string `json:"target_url"`
	Channel      string `json:"channel"`
	AgentToken   string `json:"agent_token"`
	ClientToken  string `json:"client_token"`
	AccessID     string `json:"access_id"`
	AccessSecret string `json:"access_secret"`
	URLFile      string `json:"url_file,omitempty"`
}

type agent struct {
	cfg    Config
	client *http.Client
}

func newAgent(cfg Config) (*agent, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	transport := &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		ForceAttemptHTTP2: false,
		MaxIdleConns:      64, MaxIdleConnsPerHost: 32, MaxConnsPerHost: 64,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
	}
	return &agent{cfg: cfg, client: &http.Client{
		Transport:     transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (a *agent) Run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := a.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			var established *sessionError
			if errors.As(err, &established) {
				backoff = time.Second
			}
			fmt.Fprintln(os.Stderr, "kimi-relay: relay connection ended; reconnecting")
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}
