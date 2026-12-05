package store_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/auth"
	"github.com/danleong1/llm-gateway/internal/config"
	"github.com/danleong1/llm-gateway/internal/store"
	"github.com/danleong1/llm-gateway/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m) }

func TestMigrateIsIdempotent(t *testing.T) {
	s := storetest.New(t)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}

func TestTeamsCreateListUpdate(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()

	created, err := s.CreateTeam(ctx, store.Team{ID: "search", Name: "Search", RPM: 60, MonthlyBudgetMicros: 2_010_000, SoftLimitPct: 80})
	if err != nil {
		t.Fatal(err)
	}
	if created.CreatedAt.IsZero() || created.MonthlyBudgetMicros != 2_010_000 {
		t.Errorf("created = %+v", created)
	}
	if _, err := s.CreateTeam(ctx, store.Team{ID: "search"}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("duplicate team: err = %v, want ErrConflict", err)
	}
	if _, err := s.CreateTeam(ctx, store.Team{ID: "bad", SoftLimitPct: 101}); err == nil {
		t.Error("soft_limit_pct 101 accepted")
	}
	if _, err := s.CreateTeam(ctx, store.Team{ID: "alpha"}); err != nil {
		t.Fatal(err)
	}

	teams, err := s.ListTeams(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(teams) != 2 || teams[0].ID != "alpha" || teams[1].ID != "search" {
		t.Fatalf("teams = %+v", teams)
	}

	tpm, budget := 5000, int64(0)
	updated, err := s.UpdateTeam(ctx, "search", store.TeamPatch{TPM: &tpm, MonthlyBudgetMicros: &budget})
	if err != nil {
		t.Fatal(err)
	}
	if updated.TPM != 5000 || updated.MonthlyBudgetMicros != 0 || updated.RPM != 60 || updated.Name != "Search" {
		t.Errorf("patch changed the wrong fields: %+v", updated)
	}
	if _, err := s.UpdateTeam(ctx, "nope", store.TeamPatch{TPM: &tpm}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("update missing team: err = %v, want ErrNotFound", err)
	}
	if ok, err := s.TeamExists(ctx, "search"); err != nil || !ok {
		t.Errorf("TeamExists(search) = %v, %v", ok, err)
	}
	if ok, err := s.TeamExists(ctx, "nope"); err != nil || ok {
		t.Errorf("TeamExists(nope) = %v, %v", ok, err)
	}
}

func TestKeyLookupAndRevocation(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	if _, err := s.CreateTeam(ctx, store.Team{ID: "search", RPM: 60, TPM: 1000, MonthlyBudgetMicros: 5_000_000, SoftLimitPct: 75}); err != nil {
		t.Fatal(err)
	}
	key, hash, err := auth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateKey(ctx, store.Key{ID: "k1", TeamID: "nope", Hash: hash}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("key for missing team: err = %v, want ErrNotFound", err)
	}
	created, err := s.CreateKey(ctx, store.Key{ID: "k1", TeamID: "search", Hash: hash, Prefix: key[:11], Name: "prod", RPM: 5, Models: []string{"fast"}})
	if err != nil {
		t.Fatal(err)
	}
	if created.Prefix != key[:11] || created.RevokedAt != nil {
		t.Errorf("created = %+v", created)
	}
	if _, err := s.CreateKey(ctx, store.Key{ID: "k2", TeamID: "search", Hash: hash}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("duplicate hash: err = %v, want ErrConflict", err)
	}

	p, err := s.PrincipalByHash(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if p.Key.ID != "k1" || p.Key.RPM != 5 || !p.Allows("fast") || p.Allows("smart") {
		t.Errorf("key = %+v", p.Key)
	}
	wantTeam := config.Team{ID: "search", RPM: 60, TPM: 1000, MonthlyBudgetMicros: 5_000_000, SoftLimitPct: 75}
	if p.Team.ID != wantTeam.ID || p.Team.RPM != wantTeam.RPM || p.Team.TPM != wantTeam.TPM ||
		p.Team.MonthlyBudgetMicros != wantTeam.MonthlyBudgetMicros || p.Team.SoftLimitPct != wantTeam.SoftLimitPct {
		t.Errorf("team = %+v, want %+v", p.Team, wantTeam)
	}
	if _, err := s.PrincipalByHash(ctx, auth.HashKey("gw-unknown")); !errors.Is(err, auth.ErrUnauthorized) {
		t.Errorf("unknown hash: err = %v, want ErrUnauthorized", err)
	}

	revoked, err := s.RevokeKey(ctx, "k1")
	if err != nil {
		t.Fatal(err)
	}
	if revoked.RevokedAt == nil || revoked.Hash != hash {
		t.Fatalf("revoked = %+v", revoked)
	}
	if _, err := s.PrincipalByHash(ctx, hash); !errors.Is(err, auth.ErrUnauthorized) {
		t.Errorf("revoked key: err = %v, want ErrUnauthorized", err)
	}
	again, err := s.RevokeKey(ctx, "k1")
	if err != nil || !again.RevokedAt.Equal(*revoked.RevokedAt) {
		t.Errorf("second revoke = %v, %v; want the first revocation time", again.RevokedAt, err)
	}
	if _, err := s.RevokeKey(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("revoke missing key: err = %v, want ErrNotFound", err)
	}
}

// The config file is a first-boot seed: reseeding adds what is new by ID and
// never overwrites admin changes, so PATCHed limits and revocations survive.
func TestSeedInsertsOnlyWhatIsAbsent(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	cfg, err := config.Parse([]byte(`
teams:
  - id: search
    rpm: 60
    monthly_budget_usd: 1.5
    keys: [{id: search-dev, hash: "` + auth.HashKey("gw-dev-search") + `", models: [local]}]
  - id: support
    keys: [{id: support-dev, hash: "` + auth.HashKey("gw-dev-support") + `"}]
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Seed(ctx, cfg.Teams); err != nil {
		t.Fatal(err)
	}
	p, err := s.PrincipalByHash(ctx, auth.HashKey("gw-dev-search"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Team.RPM != 60 || p.Team.MonthlyBudgetMicros != 1_500_000 || !slices.Equal(p.Key.Models, []string{"local"}) {
		t.Errorf("first seed: %+v %+v", p.Team, p.Key)
	}

	rpm := 90
	if _, err := s.UpdateTeam(ctx, "search", store.TeamPatch{RPM: &rpm}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeKey(ctx, "support-dev"); err != nil {
		t.Fatal(err)
	}
	cfg.Teams[0].RPM = 120
	cfg.Teams[0].MonthlyBudgetMicros = 9_000_000
	cfg.Teams[0].Keys[0].Models = nil
	cfg.Teams[0].Keys = append(cfg.Teams[0].Keys, config.Key{ID: "search-new", Hash: auth.HashKey("gw-dev-search-new")})
	if err := s.Seed(ctx, cfg.Teams); err != nil {
		t.Fatalf("second seed: %v", err)
	}

	p, err = s.PrincipalByHash(ctx, auth.HashKey("gw-dev-search"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Team.RPM != 90 || p.Team.MonthlyBudgetMicros != 1_500_000 || !slices.Equal(p.Key.Models, []string{"local"}) {
		t.Errorf("reseeding overwrote existing rows: %+v %+v, want rpm 90 (PATCHed), budget 1500000, models [local]", p.Team, p.Key)
	}
	if _, err := s.PrincipalByHash(ctx, auth.HashKey("gw-dev-support")); !errors.Is(err, auth.ErrUnauthorized) {
		t.Errorf("reseeding un-revoked a key: err = %v", err)
	}
	if _, err := s.PrincipalByHash(ctx, auth.HashKey("gw-dev-search-new")); err != nil {
		t.Errorf("a key new to the file was not seeded: %v", err)
	}
	teams, err := s.ListTeams(ctx)
	if err != nil || len(teams) != 2 {
		t.Fatalf("teams = %+v, %v", teams, err)
	}
}

func TestUsageInsertSummaryAndMonthSpend(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	month := store.MonthStart(time.Now())
	day1, day2 := month.Add(2*time.Hour), month.Add(26*time.Hour)
	ttft := int64(120)
	rows := []store.Usage{
		{RequestID: "r1", TeamID: "search", KeyID: "k", LogicalModel: "smart", Provider: "mock", Model: "large", PromptTokens: 10, CompletionTokens: 5, CostMicros: 300, Status: 200, Attempts: 1, TTFTMillis: &ttft, LatencyMillis: 400, CreatedAt: day1},
		{RequestID: "r2", TeamID: "search", KeyID: "k", LogicalModel: "smart", Provider: "mock", Model: "large", PromptTokens: 20, CompletionTokens: 7, CostMicros: 500, Status: 200, Attempts: 2, LatencyMillis: 900, CreatedAt: day2},
		{RequestID: "r3", TeamID: "search", KeyID: "k", LogicalModel: "smart", Status: 429, LatencyMillis: 1, CreatedAt: day2},
		{RequestID: "r4", TeamID: "support", KeyID: "s", LogicalModel: "local", Provider: "ollama", Model: "llama3.2", PromptTokens: 3, CompletionTokens: 3, CostMicros: 7, Status: 200, Attempts: 1, LatencyMillis: 50, CreatedAt: day1},
	}
	if err := s.InsertUsage(ctx, rows); err != nil {
		t.Fatal(err)
	}

	byModel, err := s.UsageSummary(ctx, "search", month, month.AddDate(0, 1, 0), store.GroupByModel)
	if err != nil {
		t.Fatal(err)
	}
	wantModel := []store.UsageGroup{
		{Group: "", Requests: 1},
		{Group: "mock/large", Requests: 2, PromptTokens: 30, CompletionTokens: 12, CostMicros: 800},
	}
	if !slices.Equal(byModel, wantModel) {
		t.Errorf("by model = %+v, want %+v", byModel, wantModel)
	}

	byDay, err := s.UsageSummary(ctx, "search", month, month.AddDate(0, 1, 0), store.GroupByDay)
	if err != nil {
		t.Fatal(err)
	}
	wantDay := []store.UsageGroup{
		{Group: day1.Format("2006-01-02"), Requests: 1, PromptTokens: 10, CompletionTokens: 5, CostMicros: 300},
		{Group: day2.Format("2006-01-02"), Requests: 2, PromptTokens: 20, CompletionTokens: 7, CostMicros: 500},
	}
	if !slices.Equal(byDay, wantDay) {
		t.Errorf("by day = %+v, want %+v", byDay, wantDay)
	}

	// [from, to) excludes rows at to.
	if got, err := s.UsageSummary(ctx, "search", month, day2, store.GroupByDay); err != nil || len(got) != 1 {
		t.Errorf("half-open range = %+v, %v", got, err)
	}

	spend, err := s.MonthSpend(ctx, day2)
	if err != nil {
		t.Fatal(err)
	}
	if spend["search"] != 800 || spend["support"] != 7 || len(spend) != 2 {
		t.Errorf("month spend = %v", spend)
	}
	if spend, err := s.MonthSpend(ctx, month.AddDate(0, 1, 0)); err != nil || len(spend) != 0 {
		t.Errorf("next month spend = %v, %v; want none", spend, err)
	}
}

// Rows can land only in a month that has a partition: this one and the next
// after EnsurePartitions, never a month further ahead.
func TestEnsurePartitionsCoversThisAndNextMonth(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	month := store.MonthStart(time.Now())
	row := func(at time.Time) []store.Usage {
		return []store.Usage{{RequestID: "r", TeamID: "t", KeyID: "k", LogicalModel: "m", Status: 200, CreatedAt: at}}
	}
	if err := s.InsertUsage(ctx, row(month.AddDate(0, 1, 0).Add(-time.Microsecond))); err != nil {
		t.Errorf("end of this month: %v", err)
	}
	if err := s.InsertUsage(ctx, row(month.AddDate(0, 2, 0).Add(-time.Microsecond))); err != nil {
		t.Errorf("end of next month: %v", err)
	}
	if err := s.InsertUsage(ctx, row(month.AddDate(0, 2, 0))); err == nil {
		t.Error("a row two months ahead was accepted without a partition")
	}

	// Running again, and a month later, creates the missing partition only.
	if err := s.EnsurePartitions(ctx, month.AddDate(0, 1, 0)); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertUsage(ctx, row(month.AddDate(0, 2, 0))); err != nil {
		t.Errorf("after the job ran a month later: %v", err)
	}
}

func TestConcurrentEnsurePartitions(t *testing.T) {
	s := storetest.New(t)
	ctx := context.Background()
	next := store.MonthStart(time.Now()).AddDate(0, 3, 0)
	errs := make(chan error, 8)
	for range 8 {
		go func() { errs <- s.EnsurePartitions(ctx, next) }()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Errorf("concurrent EnsurePartitions: %v", err)
		}
	}
}
