package db

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"pgregory.net/rapid"
)

type fakeDeviceTokenRow struct {
	id        string
	name      string
	kind      string
	role      string
	hash      string
	createdAt time.Time
	lastSeen  *time.Time
	revoked   bool
	scopes    []string
	expiresAt *time.Time
}

func formatPGTextArray(xs []string) []byte {
	if xs == nil {
		return nil
	}
	return []byte("{" + strings.Join(xs, ",") + "}")
}

func formatPGTimestamptz(t *time.Time) []byte {
	if t == nil {
		return nil
	}
	return []byte(t.UTC().Format("2006-01-02 15:04:05.999999+00"))
}

func queryFiltersExpiredTokens(sql string) bool {
	lower := strings.ToLower(sql)
	return strings.Contains(lower, "> now()")
}

func querySelectsScopesAndExpiry(sql string) bool {
	lower := strings.ToLower(sql)
	fromIdx := strings.Index(lower, " from ")
	if fromIdx < 0 {
		return false
	}
	sel := lower[:fromIdx]
	return strings.Contains(sel, "scopes") && strings.Contains(sel, "expires_at")
}

func queryInsertsScopesAndExpiry(sql string) bool {
	lower := strings.ToLower(sql)
	open := strings.Index(lower, "(")
	closeIdx := strings.Index(lower, ")")
	if open < 0 || closeIdx <= open {
		return false
	}
	cols := lower[open+1 : closeIdx]
	return strings.Contains(cols, "scopes") && strings.Contains(cols, "expires_at")
}

type fakeCenterTokenState struct {
	mu          sync.Mutex
	now         time.Time
	rows        map[string]fakeDeviceTokenRow // by hash
	insertSQLs  []string
	selectSQLs  []string
}

func openCenterTokenTestDB(t *testing.T, state *fakeCenterTokenState) *DB {
	t.Helper()
	return openWriteTestDB(t, false, func(backend *pgproto3.Backend) {
		txStatus := byte('I')
		for {
			q := readWriteTestQuery(backend)
			if q == "" {
				return
			}
			trimmed := strings.TrimSpace(q)
			upper := strings.ToUpper(trimmed)
			switch {
			case strings.HasPrefix(upper, "BEGIN"):
				txStatus = 'T'
				backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
				backend.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			case strings.HasPrefix(upper, "COMMIT"):
				txStatus = 'I'
				backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("COMMIT")})
				backend.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			case strings.HasPrefix(upper, "ROLLBACK"):
				txStatus = 'I'
				backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")})
				backend.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			case strings.HasPrefix(upper, "SELECT ") && strings.Contains(strings.ToLower(trimmed), "from device_tokens"):
				state.mu.Lock()
				state.selectSQLs = append(state.selectSQLs, trimmed)
				hasScopesExp := querySelectsScopesAndExpiry(trimmed)
				filtersExp := queryFiltersExpiredTokens(trimmed)
				fields := []pgproto3.FieldDescription{
					{Name: []byte("id"), DataTypeOID: 25, DataTypeSize: -1},
					{Name: []byte("name"), DataTypeOID: 25, DataTypeSize: -1},
					{Name: []byte("kind"), DataTypeOID: 25, DataTypeSize: -1},
					{Name: []byte("role"), DataTypeOID: 25, DataTypeSize: -1},
					{Name: []byte("created_at"), DataTypeOID: 1184, DataTypeSize: 8},
					{Name: []byte("last_seen"), DataTypeOID: 1184, DataTypeSize: 8},
				}
				if hasScopesExp {
					fields = append(fields,
						pgproto3.FieldDescription{Name: []byte("scopes"), DataTypeOID: 1009, DataTypeSize: -1},
						pgproto3.FieldDescription{Name: []byte("expires_at"), DataTypeOID: 1184, DataTypeSize: 8},
					)
				}
				fields = append(fields, pgproto3.FieldDescription{Name: []byte("token_hash"), DataTypeOID: 25, DataTypeSize: -1})
				backend.Send(&pgproto3.RowDescription{Fields: fields})

				rows := make([]fakeDeviceTokenRow, 0, len(state.rows))
				for _, r := range state.rows {
					rows = append(rows, r)
				}
				slices.SortFunc(rows, func(a, b fakeDeviceTokenRow) int {
					if a.createdAt.Before(b.createdAt) {
						return -1
					}
					if a.createdAt.After(b.createdAt) {
						return 1
					}
					return strings.Compare(a.id, b.id)
				})
				sent := 0
				for _, r := range rows {
					if r.revoked || (r.role != "full" && r.role != "answer") {
						continue
					}
					if filtersExp && r.expiresAt != nil && !r.expiresAt.After(state.now) {
						continue
					}
					vals := [][]byte{
						[]byte(r.id),
						[]byte(r.name),
						[]byte(r.kind),
						[]byte(r.role),
						formatPGTimestamptz(&r.createdAt),
						formatPGTimestamptz(r.lastSeen),
					}
					if hasScopesExp {
						vals = append(vals, formatPGTextArray(r.scopes), formatPGTimestamptz(r.expiresAt))
					}
					vals = append(vals, []byte(r.hash))
					backend.Send(&pgproto3.DataRow{Values: vals})
					sent++
				}
				state.mu.Unlock()
				backend.Send(&pgproto3.CommandComplete{CommandTag: []byte(fmt.Sprintf("SELECT %d", sent))})
				backend.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			case strings.HasPrefix(upper, "INSERT INTO DEVICE_TOKENS"):
				state.mu.Lock()
				state.insertSQLs = append(state.insertSQLs, trimmed)
				// Extract key columns by inspecting the interpolated SQL values.
				hasScopesExp := queryInsertsScopesAndExpiry(trimmed)
				filtersExp := queryFiltersExpiredTokens(trimmed)
				inserted := applyFakeCenterTokenInsert(state, trimmed, hasScopesExp, filtersExp)
				state.mu.Unlock()
				backend.Send(&pgproto3.CommandComplete{CommandTag: []byte(fmt.Sprintf("INSERT 0 %d", inserted))})
				backend.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			default:
				backend.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Code: "42601", Message: "unexpected query: " + trimmed})
				backend.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			}
			if backend.Flush() != nil {
				return
			}
		}
	})
}

func parseSimpleSQLTokens(valuesPart string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for i := 0; i < len(valuesPart); i++ {
		ch := valuesPart[i]
		if inQuote {
			if ch == '\'' {
				if i+1 < len(valuesPart) && valuesPart[i+1] == '\'' {
					cur.WriteByte('\'')
					i++
					continue
				}
				inQuote = false
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '\'':
			inQuote = true
		case ',':
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		default:
			cur.WriteByte(ch)
		}
	}
	if cur.Len() > 0 {
		out = append(out, strings.TrimSpace(cur.String()))
	}
	return out
}

func stripCast(s string) string {
	if idx := strings.Index(s, "::"); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return strings.TrimSpace(s)
}

func applyFakeCenterTokenInsert(state *fakeCenterTokenState, sql string, hasScopesExp, filtersExp bool) int {
	norm := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(sql)
	lower := strings.ToLower(norm)
	var expr string
	if idx := strings.Index(lower, " values ("); idx >= 0 {
		rest := norm[idx+len(" values ("):]
		end := strings.Index(strings.ToLower(rest), ") on conflict")
		if end < 0 {
			end = strings.LastIndex(rest, ")")
		}
		expr = rest[:end]
	} else if idx := strings.Index(lower, " select "); idx >= 0 {
		rest := norm[idx+len(" select "):]
		end := strings.Index(strings.ToLower(rest), " where ")
		if end < 0 {
			end = strings.Index(strings.ToLower(rest), " on conflict")
		}
		expr = rest[:end]
	} else {
		return 0
	}
	args := parseSimpleSQLTokens(expr)
	if len(args) < 7 {
		return 0
	}
	id := stripCast(args[0])
	name := stripCast(args[1])
	kind := stripCast(args[2])
	role := stripCast(args[3])
	hash := stripCast(args[4])
	row := fakeDeviceTokenRow{
		id:        id,
		name:      name,
		kind:      kind,
		role:      role,
		hash:      hash,
		createdAt: state.now,
	}
	if hasScopesExp && len(args) >= 9 {
		rawScopes := stripCast(args[7])
		if rawScopes != "null" && rawScopes != "NULL" {
			trimmed := strings.Trim(rawScopes, "{}")
			if trimmed == "" {
				row.scopes = []string{}
			} else {
				parts := strings.Split(trimmed, ",")
				for i := range parts {
					parts[i] = strings.Trim(strings.TrimSpace(parts[i]), `"`)
				}
				row.scopes = parts
			}
		}
		rawExp := stripCast(args[8])
		if rawExp != "null" && rawExp != "NULL" {
			for _, layout := range []string{
				time.RFC3339Nano,
				"2006-01-02 15:04:05.999999Z07:00:00",
				"2006-01-02 15:04:05.999999Z07:00",
				"2006-01-02 15:04:05.999999-07",
				"2006-01-02 15:04:05.999999Z",
				"2006-01-02 15:04:05Z07:00",
				"2006-01-02 15:04:05Z",
			} {
				if parsed, err := time.Parse(layout, rawExp); err == nil {
					u := parsed.UTC()
					row.expiresAt = &u
					break
				}
			}
		}
	}
	if filtersExp && row.expiresAt != nil && !row.expiresAt.After(state.now) {
		return 0
	}
	if _, exists := state.rows[hash]; exists {
		return 0
	}
	for _, existing := range state.rows {
		if existing.id == id {
			return 0
		}
	}
	state.rows[hash] = row
	return 1
}

func TestAppTokensAndImportPreserveScopesAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	futureExp := now.Add(2 * time.Hour)
	pastExp := now.Add(-10 * time.Minute)

	sourceState := &fakeCenterTokenState{
		now: now,
		rows: map[string]fakeDeviceTokenRow{
			"hash-scoped": {
				id: "dev_scoped", name: "Scoped", kind: "phone", role: "full", hash: "hash-scoped",
				createdAt: now.Add(-time.Minute), scopes: []string{"chat:read", "todo:write"}, expiresAt: &futureExp,
			},
			"hash-expired": {
				id: "dev_expired", name: "Expired", kind: "phone", role: "full", hash: "hash-expired",
				createdAt: now.Add(-2 * time.Minute), scopes: []string{"chat:read"}, expiresAt: &pastExp,
			},
			"hash-unbounded": {
				id: "dev_unbounded", name: "Watch", kind: "watch", role: "answer", hash: "hash-unbounded",
				createdAt: now,
			},
			"hash-link": {
				id: "dev_link", name: "Link", kind: "link", role: "link", hash: "hash-link",
				createdAt: now,
			},
		},
	}
	srcDB := openCenterTokenTestDB(t, sourceState)

	exported, err := srcDB.AppTokens(context.Background())
	if err != nil {
		t.Fatalf("AppTokens: %v", err)
	}
	byID := map[string]ExportedToken{}
	for _, e := range exported {
		byID[e.ID] = e
	}
	if _, leaked := byID["dev_expired"]; leaked {
		t.Fatalf("AppTokens exported already-expired credential: %+v", byID["dev_expired"])
	}
	scoped, ok := byID["dev_scoped"]
	if !ok {
		t.Fatalf("AppTokens omitted live scoped credential; got %+v", byID)
	}
	if !slices.Equal(scoped.Scopes, []string{"chat:read", "todo:write"}) {
		t.Fatalf("AppTokens dropped scopes: got %v, want [chat:read todo:write]", scoped.Scopes)
	}
	if scoped.ExpiresAt == nil || !scoped.ExpiresAt.Equal(futureExp) {
		t.Fatalf("AppTokens dropped expires_at: got %v, want %v", scoped.ExpiresAt, futureExp)
	}

	destState := &fakeCenterTokenState{now: now, rows: map[string]fakeDeviceTokenRow{}}
	dstDB := openCenterTokenTestDB(t, destState)
	candidates := []ExportedToken{
		scoped,
		byID["dev_unbounded"],
		{
			DeviceToken: DeviceToken{ID: "dev_expired_in", Name: "Expired", Kind: "phone", Role: "full", Scopes: []string{"chat:read"}, ExpiresAt: &pastExp},
			Hash:        "hash-expired-in",
		},
		{
			DeviceToken: DeviceToken{ID: "dev_link_in", Name: "Link", Kind: "link", Role: "link"},
			Hash:        "hash-link-in",
		},
	}
	added, err := dstDB.ImportDeviceTokens(context.Background(), candidates)
	if err != nil {
		t.Fatalf("ImportDeviceTokens: %v", err)
	}
	if added != 2 {
		t.Fatalf("ImportDeviceTokens added=%d, want 2 (only live app tokens)", added)
	}
	importedScoped, ok := destState.rows["hash-scoped"]
	if !ok {
		t.Fatal("scoped token missing on destination hub")
	}
	if !slices.Equal(importedScoped.scopes, []string{"chat:read", "todo:write"}) {
		t.Fatalf("ImportDeviceTokens widened scopes to %v, want [chat:read todo:write]", importedScoped.scopes)
	}
	if importedScoped.expiresAt == nil || !importedScoped.expiresAt.Equal(futureExp) {
		t.Fatalf("ImportDeviceTokens dropped expires_at: got %v, want %v", importedScoped.expiresAt, futureExp)
	}
	if _, resurrected := destState.rows["hash-expired-in"]; resurrected {
		t.Fatal("ImportDeviceTokens resurrected expired credential")
	}
	if _, escalated := destState.rows["hash-link-in"]; escalated {
		t.Fatal("ImportDeviceTokens accepted non-app link role")
	}
}

func TestAppTokensAndImportBoundariesRapid(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	roles := []string{"full", "answer", "link", "hub"}
	scopePool := []string{"chat:read", "todo:write", "health:read"}

	rapid.Check(t, func(rt *rapid.T) {
		srcState := &fakeCenterTokenState{now: now, rows: map[string]fakeDeviceTokenRow{}}
		count := rapid.IntRange(1, 8).Draw(rt, "count")
		expectedLive := map[string]fakeDeviceTokenRow{}
		allImport := make([]ExportedToken, 0, count)

		for i := range count {
			role := rapid.SampledFrom(roles).Draw(rt, fmt.Sprintf("role_%d", i))
			revoked := rapid.Bool().Draw(rt, fmt.Sprintf("rev_%d", i))
			var scopes []string
			if rapid.Bool().Draw(rt, fmt.Sprintf("has_scopes_%d", i)) {
				n := rapid.IntRange(1, len(scopePool)).Draw(rt, fmt.Sprintf("n_scopes_%d", i))
				scopes = append([]string(nil), scopePool[:n]...)
			}
			var exp *time.Time
			switch rapid.IntRange(0, 2).Draw(rt, fmt.Sprintf("exp_%d", i)) {
			case 1:
				e := now.Add(time.Hour)
				exp = &e
			case 2:
				e := now.Add(-time.Hour)
				exp = &e
			}
			id := fmt.Sprintf("dev_%d", i)
			hash := fmt.Sprintf("hash_%d", i)
			row := fakeDeviceTokenRow{
				id: id, name: "d", kind: "phone", role: role, hash: hash,
				createdAt: now.Add(time.Duration(i) * time.Second),
				revoked:   revoked, scopes: scopes, expiresAt: exp,
			}
			srcState.rows[hash] = row
			isLiveApp := (role == "full" || role == "answer") && !revoked && (exp == nil || exp.After(now))
			if isLiveApp {
				expectedLive[id] = row
			}
			if !revoked {
				allImport = append(allImport, ExportedToken{
					DeviceToken: DeviceToken{ID: id, Name: "d", Kind: "phone", Role: role, CreatedAt: row.createdAt, Scopes: scopes, ExpiresAt: exp},
					Hash:        hash,
				})
			}
		}

		srcDB := openCenterTokenTestDB(t, srcState)
		exported, err := srcDB.AppTokens(context.Background())
		if err != nil {
			rt.Fatalf("AppTokens: %v", err)
		}
		if len(exported) != len(expectedLive) {
			rt.Fatalf("AppTokens len=%d want=%d", len(exported), len(expectedLive))
		}
		for _, e := range exported {
			want, ok := expectedLive[e.ID]
			if !ok {
				rt.Fatalf("unexpected exported token %+v", e)
			}
			if !slices.Equal(e.Scopes, want.scopes) {
				rt.Fatalf("exported %s scopes=%v want=%v", e.ID, e.Scopes, want.scopes)
			}
			if (e.ExpiresAt == nil) != (want.expiresAt == nil) || (e.ExpiresAt != nil && !e.ExpiresAt.Equal(*want.expiresAt)) {
				rt.Fatalf("exported %s expires=%v want=%v", e.ID, e.ExpiresAt, want.expiresAt)
			}
		}

		dstState := &fakeCenterTokenState{now: now, rows: map[string]fakeDeviceTokenRow{}}
		dstDB := openCenterTokenTestDB(t, dstState)
		added, err := dstDB.ImportDeviceTokens(context.Background(), allImport)
		if err != nil {
			rt.Fatalf("ImportDeviceTokens: %v", err)
		}
		if added != len(expectedLive) {
			rt.Fatalf("ImportDeviceTokens added=%d want=%d", added, len(expectedLive))
		}
		if replay, err := dstDB.ImportDeviceTokens(context.Background(), allImport); err != nil || replay != 0 {
			rt.Fatalf("replay ImportDeviceTokens: added=%d err=%v", replay, err)
		}
		for _, want := range expectedLive {
			got, ok := dstState.rows[want.hash]
			if !ok {
				rt.Fatalf("missing imported row %s", want.id)
			}
			if !slices.Equal(got.scopes, want.scopes) {
				rt.Fatalf("imported %s scopes=%v want=%v", want.id, got.scopes, want.scopes)
			}
			if (got.expiresAt == nil) != (want.expiresAt == nil) || (got.expiresAt != nil && !got.expiresAt.Equal(*want.expiresAt)) {
				rt.Fatalf("imported %s expires=%v want=%v", want.id, got.expiresAt, want.expiresAt)
			}
		}
	})
}

func TestAppTokensAndImportPreserveScopesAndExpiryRealPostgres(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	const prefix = "dev_ct_pg_"
	if _, err := d.pool.Exec(ctx, `DELETE FROM device_tokens WHERE id LIKE $1`, prefix+"%"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	futureExp := now.Add(2 * time.Hour)
	pastExp := now.Add(-10 * time.Minute)
	for _, x := range []struct {
		tok  DeviceToken
		hash string
	}{
		{DeviceToken{ID: prefix + "scoped", Name: "Scoped", Kind: "phone", Role: "full", Scopes: []string{"chat:read", "todo:write"}, ExpiresAt: &futureExp}, prefix + "hash_scoped"},
		{DeviceToken{ID: prefix + "expired", Name: "Expired", Kind: "phone", Role: "full", Scopes: []string{"chat:read"}, ExpiresAt: &pastExp}, prefix + "hash_expired"},
	} {
		if err := d.CreateDeviceToken(ctx, x.tok, x.hash); err != nil {
			t.Fatal(err)
		}
	}
	exported, err := d.AppTokens(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]ExportedToken{}
	for _, e := range exported {
		if strings.HasPrefix(e.ID, prefix) {
			byID[e.ID] = e
		}
	}
	if _, leaked := byID[prefix+"expired"]; leaked {
		t.Fatal("AppTokens exported expired token")
	}
	scoped, ok := byID[prefix+"scoped"]
	if !ok || !slices.Equal(scoped.Scopes, []string{"chat:read", "todo:write"}) || scoped.ExpiresAt == nil || !scoped.ExpiresAt.Equal(futureExp) {
		t.Fatalf("unexpected exported scoped token: %+v", scoped)
	}
	if _, err := d.pool.Exec(ctx, `DELETE FROM device_tokens WHERE id LIKE $1`, prefix+"%"); err != nil {
		t.Fatal(err)
	}
	n, err := d.ImportDeviceTokens(ctx, []ExportedToken{
		scoped,
		{DeviceToken: DeviceToken{ID: prefix + "expired2", Name: "Expired", Kind: "phone", Role: "full", ExpiresAt: &pastExp}, Hash: prefix + "hash_expired2"},
		{DeviceToken: DeviceToken{ID: prefix + "link", Name: "Link", Kind: "link", Role: "link"}, Hash: prefix + "hash_link"},
	})
	if err != nil || n != 1 {
		t.Fatalf("ImportDeviceTokens = (%d, %v), want (1, nil)", n, err)
	}
	got, err := d.DeviceTokenByHash(ctx, prefix+"hash_scoped")
	if err != nil || got == nil || !slices.Equal(got.Scopes, []string{"chat:read", "todo:write"}) || got.ExpiresAt == nil || !got.ExpiresAt.Equal(futureExp) {
		t.Fatalf("imported scoped token = %+v, err=%v", got, err)
	}
}
