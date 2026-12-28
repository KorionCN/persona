package db

import (
	"math"
	"strconv"
	"testing"
	"time"

	"pgregory.net/rapid"
)

func TestParsePGTimeoutEnvPreventsInt64Overflow(t *testing.T) {
	// 10^13 ms exceeds math.MaxInt64 / time.Millisecond (~9.22e12), wrapping
	// time.Duration(ms)*time.Millisecond to a negative duration without clamping.
	t.Setenv("PERSONA_DB_STATEMENT_TIMEOUT", "10000000000000")
	d, ok := parsePGTimeoutEnv("PERSONA_DB_STATEMENT_TIMEOUT")
	if !ok {
		t.Fatal("parsePGTimeoutEnv rejected valid positive millisecond integer")
	}
	if d <= 0 {
		t.Fatalf("parsePGTimeoutEnv overflowed to non-positive duration %s", d)
	}
	if d > time.Duration(math.MaxInt32)*time.Millisecond {
		t.Fatalf("parsePGTimeoutEnv duration %s exceeds PostgreSQL INT_MAX ms", d)
	}
}

func TestApplySessionTimeoutsClampsToPostgresInt32Bounds(t *testing.T) {
	// PostgreSQL rejects statement_timeout / idle_in_transaction_session_timeout /
	// lock_timeout values > 2147483647 ms (SQLSTATE 22023) during startup handshake.
	over := 30 * 24 * time.Hour // 2,592,000,000 ms > 2,147,483,647 ms
	cfg := newOpenConfig([]OpenOption{
		WithStatementTimeout(over),
		WithSessionTimeouts(over, over),
	})
	params := map[string]string{}
	applySessionTimeouts(params, PoolForeground, cfg)

	for _, key := range []string{"statement_timeout", "idle_in_transaction_session_timeout", "lock_timeout"} {
		raw, ok := params[key]
		if !ok {
			t.Fatalf("missing %s in params: %+v", key, params)
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			t.Fatalf("param %s = %q is not an int64: %v", key, raw, err)
		}
		if v < 1 || v > math.MaxInt32 {
			t.Fatalf("param %s = %d outside PostgreSQL valid positive range [1, %d]", key, v, math.MaxInt32)
		}
	}
}

func TestRapidSessionTimeoutBounds(t *testing.T) {
	roles := []PoolRole{PoolPrimary, PoolForeground, PoolBackground, PoolControl, PoolLease, PoolSend, PoolExtension}
	rapid.Check(t, func(rt *rapid.T) {
		role := rapid.SampledFrom(roles).Draw(rt, "role")
		stmt := time.Duration(rapid.Int64Range(-10, math.MaxInt64).Draw(rt, "stmt"))
		idle := time.Duration(rapid.Int64Range(-10, math.MaxInt64).Draw(rt, "idle"))
		lock := time.Duration(rapid.Int64Range(-10, math.MaxInt64).Draw(rt, "lock"))

		cfg := newOpenConfig([]OpenOption{
			WithStatementTimeout(stmt),
			WithSessionTimeouts(idle, lock),
		})
		resolved := resolvePoolSessionTimeouts(role, cfg)
		maxDur := time.Duration(math.MaxInt32) * time.Millisecond
		for name, d := range map[string]time.Duration{
			"statement": resolved.Statement,
			"idle":      resolved.IdleInTx,
			"lock":      resolved.LockTimeout,
		} {
			if d < 0 || d > maxDur {
				rt.Fatalf("resolved %s timeout %s outside [0, %s]", name, d, maxDur)
			}
		}

		params := map[string]string{}
		applySessionTimeouts(params, role, cfg)
		for _, key := range []string{"statement_timeout", "idle_in_transaction_session_timeout", "lock_timeout"} {
			raw, exists := params[key]
			if !exists {
				continue
			}
			ms, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || ms < 1 || ms > math.MaxInt32 {
				rt.Fatalf("emitted %s=%q outside PostgreSQL [1, %d]", key, raw, math.MaxInt32)
			}
		}
	})
}
