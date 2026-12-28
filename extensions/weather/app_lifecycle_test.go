package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
	"pgregory.net/rapid"
)

func weatherInit(cfgJSON string) *ext.Init {
	return &ext.Init{InitializeParams: wire.InitializeParams{
		Config: json.RawMessage(cfgJSON),
	}}
}

func TestWeatherInitFailClosedOnBadConfigAndNilParams(t *testing.T) {
	a := newApp()
	if _, err := a.init(t.Context(), weatherInit(`{"cities":["北京 39.9,116.4"],"temperature_unit":"fahrenheit","wind_unit":"ms"}`), nil); err != nil {
		t.Fatalf("initial init: %v", err)
	}
	a.recordRead(reading{at: time.Now()}, nil)

	// Re-init with corrupt config must fail closed instead of retaining old cities/units and "ok" status.
	if _, err := a.init(t.Context(), weatherInit(`{"cities": 123}`), nil); err == nil {
		t.Fatal("expected init error on invalid config")
	}
	cfg, cities, bad := a.snapshotConfig()
	if cfg.TemperatureUnit != "" || cfg.WindUnit != "" || len(cities) != 0 || len(bad) != 0 {
		t.Fatalf("failed re-init retained prior config: cfg=%+v cities=%+v bad=%+v", cfg, cities, bad)
	}
	if st := a.status(); st.State != "error" || st.LastSync != nil {
		t.Fatalf("status after failed re-init = %+v, want error with nil LastSync", st)
	}

	// Recovery with valid init clears the failed-init error state.
	if _, err := a.init(t.Context(), weatherInit(`{"cities":["上海"]}`), nil); err != nil {
		t.Fatalf("recovery init failed: %v", err)
	}
	if st := a.status(); st.State != "ok" || st.Error != "" {
		t.Fatalf("status after valid re-init = %+v, want ok with empty error", st)
	}

	// Nil Init params must return error without panicking and fail closed.
	if _, err := a.init(t.Context(), nil, nil); err == nil {
		t.Fatal("expected error for nil Init")
	}
	_, cities, _ = a.snapshotConfig()
	if len(cities) != 0 {
		t.Fatalf("nil init retained previous cities: %+v", cities)
	}
	if st := a.status(); st.State != "error" {
		t.Fatalf("status after nil init = %+v, want error", st)
	}

	// Nil receiver must return error without panicking.
	var nilApp *app
	if _, err := nilApp.init(t.Context(), weatherInit(`{}`), nil); err == nil {
		t.Fatal("expected error for nil app receiver")
	}
}

func TestWeatherConnectorWhitespaceAndStrictObjectParams(t *testing.T) {
	a := newApp()
	if _, err := a.init(t.Context(), weatherInit(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	// Whitespace-only params should be treated as empty object.
	for _, ws := range []string{" ", "  \t\n "} {
		if _, err := a.connector(t.Context(), "status", json.RawMessage(ws)); err != nil {
			t.Fatalf("connector status rejected whitespace-only params %q: %v", ws, err)
		}
	}
	// Non-object JSON or trailing tokens must be rejected with invalid error code.
	for _, bad := range []string{`null`, `[]`, `123`, `{} {}`} {
		_, err := a.connector(t.Context(), "status", json.RawMessage(bad))
		if err == nil {
			t.Errorf("connector accepted non-object/trailing params %q", bad)
		}
	}
}

func TestWeatherRecordReadNilLogfNoPanic(t *testing.T) {
	a := &app{}
	_, err := a.recordRead(reading{}, errors.New("upstream down"))
	if err == nil {
		t.Fatal("expected error")
	}
	if st := a.status(); st.State != "error" {
		t.Fatalf("status = %+v, want error", st)
	}
}

func TestWeatherAppLifecycleRapid(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		a := newApp()
		a.logf = func(string, ...any) {}

		wantUnit := ""
		wantState := "ok"
		haveSync := false
		haveCities := false

		steps := rapid.IntRange(1, 20).Draw(rt, "steps")
		for i := range steps {
			op := rapid.IntRange(0, 4).Draw(rt, "op")
			switch op {
			case 0: // valid init
				unit := rapid.SampledFrom([]string{"celsius", "fahrenheit"}).Draw(rt, "unit")
				raw := `{"cities":["北京 39.9,116.4"],"temperature_unit":"` + unit + `"}`
				if _, err := a.init(context.Background(), weatherInit(raw), nil); err != nil {
					rt.Fatalf("step %d: valid init failed: %v", i, err)
				}
				wantUnit = unit
				wantState = "ok"
				haveCities = true

			case 1: // invalid config init
				if _, err := a.init(context.Background(), weatherInit(`{"cities":false}`), nil); err == nil {
					rt.Fatalf("step %d: invalid config init succeeded", i)
				}
				wantUnit = ""
				wantState = "error"
				haveSync = false
				haveCities = false

			case 2: // nil init
				if _, err := a.init(context.Background(), nil, nil); err == nil {
					rt.Fatalf("step %d: nil init succeeded", i)
				}
				wantUnit = ""
				wantState = "error"
				haveSync = false
				haveCities = false

			case 3: // record successful read
				now := time.Now().Add(time.Duration(i+1) * time.Second)
				_, _ = a.recordRead(reading{at: now}, nil)
				haveSync = true
				wantState = "ok"

			case 4: // record error or canceled read
				if rapid.Bool().Draw(rt, "canceled") {
					_, _ = a.recordRead(reading{}, context.Canceled)
				} else {
					a.mu.Lock()
					if !a.lastOK.IsZero() && !time.Now().After(a.lastOK) {
						a.lastOK = time.Now().Add(-time.Second)
					}
					a.mu.Unlock()
					_, _ = a.recordRead(reading{}, errors.New("upstream error"))
					wantState = "error"
				}
			}

			cfg, cities, _ := a.snapshotConfig()
			if cfg.TemperatureUnit != wantUnit {
				rt.Fatalf("step %d: unit=%q, want %q", i, cfg.TemperatureUnit, wantUnit)
			}
			if haveCities && len(cities) == 0 {
				rt.Fatalf("step %d: expected configured cities", i)
			}
			if !haveCities && len(cities) != 0 {
				rt.Fatalf("step %d: expected cleared cities after failed init, got %+v", i, cities)
			}
			st := a.status()
			if st.State != wantState {
				rt.Fatalf("step %d: status.State=%q, want %q (status=%+v)", i, st.State, wantState, st)
			}
			if (st.LastSync != nil) != haveSync {
				rt.Fatalf("step %d: LastSync present=%v, want %v", i, st.LastSync != nil, haveSync)
			}
		}
	})
}
