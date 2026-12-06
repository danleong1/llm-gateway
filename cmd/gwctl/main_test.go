package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/admin"
	"github.com/danleong1/llm-gateway/internal/auth"
	"github.com/danleong1/llm-gateway/internal/store"
	"github.com/danleong1/llm-gateway/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m) }

func TestParseUSDMicros(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int64
		ok   bool
	}{
		{"0", 0, true}, {"1.5", 1_500_000, true}, {"2.01", 2_010_000, true}, {"0.000001", 1, true},
		{"1000.07", 1_000_070_000, true}, {"12.", 12_000_000, true},
		{"", 0, false}, {".5", 0, false}, {"-1", 0, false}, {"1.0000001", 0, false},
		{"1.-5", 0, false}, {"abc", 0, false}, {"1e3", 0, false}, {"99999999999999", 0, false},
	} {
		got, err := parseUSDMicros(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("parseUSDMicros(%q) = %d, %v; want %d, ok=%v", tc.in, got, err, tc.want, tc.ok)
		}
	}
}

// gwctl against the real admin API and a real Postgres.
func TestAdminCommands(t *testing.T) {
	st := storetest.New(t)
	authn := auth.NewCached(st, time.Minute)
	srv := httptest.NewServer(admin.New(st, authn, "tok", slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(srv.Close)
	env := map[string]string{"GATEWAY_URL": srv.URL, "GATEWAY_ADMIN_TOKEN": "tok"}
	gwctl := func(args ...string) (map[string]any, error) {
		t.Helper()
		var out bytes.Buffer
		if err := run(args, func(k string) string { return env[k] }, &out); err != nil {
			return nil, err
		}
		var body map[string]any
		if err := json.Unmarshal(out.Bytes(), &body); err != nil {
			t.Fatalf("gwctl %v printed %q: %v", args, out.String(), err)
		}
		return body, nil
	}

	team, err := gwctl("team", "create", "search", "-rpm", "60", "-budget-usd", "2.01", "-soft-limit-pct", "80")
	if err != nil || team["monthly_budget_micros"] != 2_010_000.0 || team["rpm"] != 60.0 {
		t.Fatalf("team create: %v, %v", team, err)
	}
	list, err := gwctl("team", "list")
	if data, _ := list["data"].([]any); err != nil || len(data) != 1 {
		t.Fatalf("team list: %v, %v", list, err)
	}

	key, err := gwctl("key", "create", "-name", "ci", "search", "-models", "smart,fast")
	if err != nil {
		t.Fatal(err)
	}
	plaintext, _ := key["key"].(string)
	p, err := st.PrincipalByHash(context.Background(), auth.HashKey(plaintext))
	if err != nil || p.Team.ID != "search" || !p.Allows("fast") || p.Allows("local") {
		t.Fatalf("created key: %+v, %v", p, err)
	}
	if revoked, err := gwctl("key", "revoke", key["id"].(string)); err != nil || revoked["revoked_at"] == nil {
		t.Fatalf("key revoke: %v, %v", revoked, err)
	}

	if err := st.InsertUsage(context.Background(), []store.Usage{{RequestID: "r", TeamID: "search", KeyID: "k", LogicalModel: "m", Provider: "a", Model: "x", CostMicros: 42, Status: 200, Attempts: 1, CreatedAt: time.Now().Add(-time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	usage, err := gwctl("usage", "search", "-group-by", "day")
	if total, _ := usage["total"].(map[string]any); err != nil || usage["group_by"] != "day" || total["cost_micros"] != 42.0 {
		t.Fatalf("usage: %v, %v", usage, err)
	}

	if _, err := gwctl("team", "create", "search"); err == nil || !strings.Contains(err.Error(), "409 conflict") {
		t.Errorf("duplicate team: err = %v, want the API's 409 conflict", err)
	}
	if _, err := gwctl("team", "list", "-token", "wrong"); err == nil || !strings.Contains(err.Error(), "authentication_error") {
		t.Errorf("wrong token: err = %v", err)
	}
	delete(env, "GATEWAY_ADMIN_TOKEN")
	if _, err := gwctl("team", "list"); err == nil || !strings.Contains(err.Error(), "no admin token") {
		t.Errorf("no token: err = %v", err)
	}
	for _, args := range [][]string{{}, {"team"}, {"team", "create"}, {"key", "revoke"}, {"usage"}, {"nope"}} {
		if err := run(args, func(string) string { return "tok" }, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("gwctl %v: err = %v, want usage", args, err)
		}
	}
}
