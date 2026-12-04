package accounting

import (
	"bytes"
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"go.etcd.io/bbolt"
)

func openTestStore(t *testing.T, path string) *Store {
	t.Helper()
	s, errOpen := Open(path, config.UsageAccountingConfig{Enabled: config.BoolPtr(true)})
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	t.Cleanup(func() {
		if errClose := s.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	return s
}

func sampleRecord(id, auth string) usage.Record {
	return usage.Record{RequestID: id, AuthIndex: auth, AccountKey: auth, Provider: "openai", Model: "model", RequestedAt: time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC), Detail: usage.Detail{Reported: true, InputTokens: 1000, OutputTokens: 200, ReasoningTokens: 50, TokenBreakdown: usage.NewSubsetTokenBreakdown(1000, 0, 0, 200, 50, 0)}}
}

func TestLedgerDurabilityDedupAndPrivacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openTestStore(t, path)
	if errInstall := s.InstallPrices(pricePayload(t, map[string]string{"model": `tier("standard", p * 2 + c * 10)`}), "test"); errInstall != nil {
		t.Fatal(errInstall)
	}
	record := sampleRecord("execution-a", "auth-a")
	record.APIKey = "secret-client-key-never-store"
	record.AccessTokenSHA256 = "token-fingerprint-never-store"
	record.Source = "secret-upstream-key-never-store"
	for i := 0; i < 3; i++ {
		if errRecord := s.Record(context.Background(), record); errRecord != nil {
			t.Fatal(errRecord)
		}
	}
	if errProcess := s.ProcessPending(); errProcess != nil {
		t.Fatal(errProcess)
	}
	accounts, total, errList := s.Accounts(Query{})
	if errList != nil || total != 1 {
		t.Fatalf("accounts: %v %d", errList, total)
	}
	account := accounts[0]
	if account.Totals.Executions != 1 || account.Totals.OutputTokens != 200 {
		t.Fatal(account)
	}
	assertUSD(t, account.Totals.OutputUSD, "0.002")
	assertUSD(t, account.Totals.TotalUSD, "0.004")
	if errClose := s.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	for _, secret := range []string{record.APIKey, record.AccessTokenSHA256, record.Source} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatal("ledger persisted secret material")
		}
	}
	reopened := openTestStore(t, path)
	if errRecord := reopened.Record(context.Background(), record); errRecord != nil {
		t.Fatal(errRecord)
	}
	if errProcess := reopened.ProcessPending(); errProcess != nil {
		t.Fatal(errProcess)
	}
	got, errGet := reopened.Account(account.ID, Query{})
	if errGet != nil || got.Account.Totals.Executions != 1 {
		t.Fatalf("restart duplicated event: %+v %v", got, errGet)
	}
}

func TestLedgerSnapshotsFiltersFailuresAndRetention(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "usage.db"))
	if errInstall := s.InstallPrices(pricePayload(t, map[string]string{"model": `tier("standard", p * 1 + c * 10)`}), "old"); errInstall != nil {
		t.Fatal(errInstall)
	}
	first := sampleRecord("one", "account")
	first.RequestedAt = first.RequestedAt.AddDate(0, 0, -1)
	if errRecord := s.Record(context.Background(), first); errRecord != nil {
		t.Fatal(errRecord)
	}
	if errInstall := s.InstallPrices(pricePayload(t, map[string]string{"model": `tier("standard", p * 1 + c * 20)`}), "new"); errInstall != nil {
		t.Fatal(errInstall)
	}
	second := sampleRecord("two", "account")
	second.Failed = true
	if errRecord := s.Record(context.Background(), second); errRecord != nil {
		t.Fatal(errRecord)
	}
	child := sampleRecord("child", "account")
	child.ParentExecutionID = "two"
	if errRecord := s.Record(context.Background(), child); errRecord != nil {
		t.Fatal(errRecord)
	}
	missing := sampleRecord("missing", "another-account")
	missing.Detail = usage.Detail{}
	if errRecord := s.Record(context.Background(), missing); errRecord != nil {
		t.Fatal(errRecord)
	}
	if errProcess := s.ProcessPending(); errProcess != nil {
		t.Fatal(errProcess)
	}
	accounts, total, errList := s.Accounts(Query{Sort: "output_usd"})
	if errList != nil || total != 2 {
		t.Fatal(errList, total)
	}
	a := accounts[0]
	assertUSD(t, a.Totals.OutputUSD, "0.010")
	if a.Totals.Executions != 2 || a.Totals.UsageEvents != 3 || a.Totals.Partial != 1 {
		t.Fatal(a)
	}
	filtered, _, errFilter := s.Accounts(Query{From: "2026-11-09", To: "2026-11-09", Model: "model", Sort: "output_usd"})
	if errFilter != nil {
		t.Fatal(errFilter)
	}
	assertUSD(t, filtered[0].Totals.OutputUSD, "0.008")
	events, n, errEvents := s.Events(a.ID, Query{Limit: 1})
	if errEvents != nil || n != 3 || len(events) != 1 {
		t.Fatal(errEvents, n, events)
	}
	s.mu.Lock()
	s.nowFunc = func() time.Time { return time.Now().UTC().AddDate(0, 0, 31) }
	s.mu.Unlock()
	if errPrune := s.Prune(); errPrune != nil {
		t.Fatal(errPrune)
	}
	_, n, errEvents = s.Events(a.ID, Query{})
	if errEvents != nil || n != 0 {
		t.Fatal(errEvents, n)
	}
	if errRecord := s.Record(context.Background(), first); errRecord != nil {
		t.Fatal(errRecord)
	}
	if errProcess := s.ProcessPending(); errProcess != nil {
		t.Fatal(errProcess)
	}
	got, errGet := s.Account(a.ID, Query{})
	if errGet != nil {
		t.Fatal(errGet)
	}
	assertUSD(t, got.Account.Totals.OutputUSD, "0.010")
}

func TestLedgerReplaysCommittedPendingEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openTestStore(t, path)
	if errRecord := s.Record(context.Background(), sampleRecord("original", "account")); errRecord != nil {
		t.Fatal(errRecord)
	}
	if errProcess := s.ProcessPending(); errProcess != nil {
		t.Fatal(errProcess)
	}
	accounts, _, _ := s.Accounts(Query{})
	events, _, _ := s.Events(accounts[0].ID, Query{})
	event := events[0]
	event.ID = "committed-before-crash"
	event.Valuation.Status = "pending"
	if errClose := s.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	db, errOpen := bbolt.Open(path, 0600, nil)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	errUpdate := db.Update(func(tx *bbolt.Tx) error {
		if errPut := put(tx.Bucket([]byte("events")), event.ID, event); errPut != nil {
			return errPut
		}
		if errPut := tx.Bucket([]byte("dedup")).Put([]byte(event.ID), []byte{1}); errPut != nil {
			return errPut
		}
		if errPut := tx.Bucket([]byte("account-events")).Put([]byte(eventIndexKey(event)), []byte(event.ID)); errPut != nil {
			return errPut
		}
		return tx.Bucket([]byte("pending")).Put([]byte(event.ID), []byte{1})
	})
	if errUpdate != nil {
		t.Fatal(errUpdate)
	}
	if errClose := db.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	reopened := openTestStore(t, path)
	if errProcess := reopened.ProcessPending(); errProcess != nil {
		t.Fatal(errProcess)
	}
	if errRecord := reopened.Record(context.Background(), sampleRecord(event.ID, "account")); errRecord != nil {
		t.Fatal(errRecord)
	}
	if errProcess := reopened.ProcessPending(); errProcess != nil {
		t.Fatal(errProcess)
	}
	account, errGet := reopened.Account(event.AccountID, Query{})
	if errGet != nil || account.Account.Totals.Executions != 2 || reopened.Status().Pending != 0 {
		t.Fatal(account, errGet)
	}
}

func TestTotalsRejectOverflowWithoutChangingHistory(t *testing.T) {
	total := Totals{OutputTokens: math.MaxInt64, OutputUSD: "1.25"}
	before := total
	if errMerge := total.merge(Totals{Executions: 1, OutputTokens: 1, OutputUSD: "2"}); errMerge == nil {
		t.Fatal("token overflow accepted")
	}
	if total != before {
		t.Fatal("failed merge changed totals")
	}
}

func TestLedgerExplicitBindingsAndModelAliases(t *testing.T) {
	cfg := config.UsageAccountingConfig{Enabled: config.BoolPtr(true), AccountBindings: map[string]string{"old-credential": "stable", "new-credential": "stable"}, ModelAliases: map[string]string{"upstream-alias": "gpt-6.2-sol"}}
	s, errOpen := Open(filepath.Join(t.TempDir(), "usage.db"), cfg)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	defer func() {
		if errClose := s.Close(); errClose != nil {
			t.Error(errClose)
		}
	}()
	for _, credential := range []string{"old-credential", "new-credential", "another-account"} {
		record := sampleRecord(credential, credential)
		record.UpstreamModel = "upstream-alias"
		if errRecord := s.Record(context.Background(), record); errRecord != nil {
			t.Fatal(errRecord)
		}
	}
	if errProcess := s.ProcessPending(); errProcess != nil {
		t.Fatal(errProcess)
	}
	accounts, n, errAccounts := s.Accounts(Query{Sort: "output_tokens"})
	if errAccounts != nil || n != 2 || accounts[0].Totals.Executions != 2 {
		t.Fatal(accounts, n, errAccounts)
	}
	events, n, errEvents := s.Events(accounts[0].ID, Query{})
	if errEvents != nil || n != 2 || events[0].PricingModel != "gpt-6.2-sol" || events[0].Valuation.Status != "priced" {
		t.Fatal(events, n, errEvents)
	}
}

func TestLedgerEnsureAccountsPersistsAddedAtAndLookup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openTestStore(t, path)
	addedTime := time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC)
	auth := &cliproxyauth.Auth{
		ID:        "claude-main.json",
		FileName:  "claude-main.json",
		Provider:  "claude",
		Label:     "claude-main.json",
		CreatedAt: addedTime,
		Metadata:  map[string]any{"account_id": "acct-stable-123"},
	}
	if errEnsure := s.EnsureAccounts([]*cliproxyauth.Auth{auth}); errEnsure != nil {
		t.Fatal(errEnsure)
	}

	// Simulate an OAuth token refresh bumping CreatedAt / file ModTime later.
	refreshedAuth := &cliproxyauth.Auth{
		ID:        "claude-main.json",
		FileName:  "claude-main.json",
		Provider:  "claude",
		Label:     "claude-main.json",
		CreatedAt: addedTime.Add(48 * time.Hour),
		Metadata:  map[string]any{"account_id": "acct-stable-123"},
	}
	if errEnsure := s.EnsureAccounts([]*cliproxyauth.Auth{refreshedAuth}); errEnsure != nil {
		t.Fatal(errEnsure)
	}

	lookedUp, currency, errLookup := s.LookupAccounts([]*cliproxyauth.Auth{refreshedAuth})
	if errLookup != nil || currency != "CNY" {
		t.Fatalf("lookup failed: %v currency=%q", errLookup, currency)
	}
	acc, ok := lookedUp[AuthLookupKey(refreshedAuth)]
	if !ok {
		t.Fatalf("missing ensured account in lookup")
	}
	if !acc.AddedAt.Equal(addedTime) {
		t.Fatalf("AddedAt overwritten after refresh: got %v, want %v", acc.AddedAt, addedTime)
	}
	assertUSD(t, acc.Totals.TotalUSD, "0")

	// Record a claude-opus-5-5 usage event and verify it merges into the same ensured account.
	accountKey, accountLabel := IdentityForAuth(refreshedAuth)
	rec := usage.Record{
		RequestID:    "exec-claude-1",
		AuthID:       refreshedAuth.ID,
		AuthIndex:    refreshedAuth.Index,
		AccountKey:   accountKey,
		AccountLabel: accountLabel,
		Provider:     "claude",
		Model:        "claude-opus-5-5",
		RequestedAt:  addedTime.Add(2 * time.Hour),
		Detail: usage.Detail{
			Reported:       true,
			InputTokens:    1_000_000,
			OutputTokens:   1_000_000,
			TokenBreakdown: usage.NewSubsetTokenBreakdown(1_000_000, 0, 0, 1_000_000, 0, 0),
		},
	}
	if errRecord := s.Record(context.Background(), rec); errRecord != nil {
		t.Fatal(errRecord)
	}
	if errProcess := s.ProcessPending(); errProcess != nil {
		t.Fatal(errProcess)
	}
	lookedUp, _, errLookup = s.LookupAccounts([]*cliproxyauth.Auth{refreshedAuth})
	if errLookup != nil {
		t.Fatal(errLookup)
	}
	acc = lookedUp[AuthLookupKey(refreshedAuth)]
	if !acc.AddedAt.Equal(addedTime) || acc.Totals.Executions != 1 {
		t.Fatalf("unexpected account state after usage: %+v", acc)
	}
	// Claude Max (1.0): 1M*4 + 1M*20 = 24 CNY.
	assertUSD(t, acc.Totals.TotalUSD, "24")
	assertUSD(t, acc.Totals.OutputUSD, "20")
}

func TestLedgerRollupsTimezoneAndGranularity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s := openTestStore(t, path)
	// Fix store clock so retention cutoff is deterministic.
	s.nowFunc = func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) }

	// Event 1: 2026-12-01 15:30 UTC -> 2026-12-01 23:30 Asia/Shanghai
	// Event 2: 2026-12-01 16:30 UTC -> 2026-12-02 00:30 Asia/Shanghai (crosses UTC+8 midnight!)
	r1 := sampleRecord("exec-tz-1", "acct-claude")
	r1.Provider = "claude"
	r1.PoolID = "pool-claude-max"
	r1.Model = "claude-opus-5-5"
	r1.UpstreamModel = "claude-opus-5-5"
	r1.RequestedAt = time.Date(2026, 12, 1, 15, 30, 0, 0, time.UTC)

	r2 := sampleRecord("exec-tz-2", "acct-claude")
	r2.Provider = "claude"
	r2.PoolID = "pool-claude-max"
	r2.Model = "claude-opus-5-5"
	r2.UpstreamModel = "claude-opus-5-5"
	r2.RequestedAt = time.Date(2026, 12, 1, 16, 30, 0, 0, time.UTC)

	for _, rec := range []usage.Record{r1, r2} {
		if errRec := s.Record(context.Background(), rec); errRec != nil {
			t.Fatal(errRec)
		}
	}
	if errProc := s.ProcessPending(); errProc != nil {
		t.Fatal(errProc)
	}

	// UTC daily collapses both events into 2026-12-01.
	utcRows, utcTotal, utcMode, errUTC := s.Rollups(Query{From: "2026-12-01", To: "2026-12-02"})
	if errUTC != nil || utcTotal != 1 || len(utcRows) != 1 || utcMode != "utc_daily" {
		t.Fatalf("unexpected UTC rollup: rows=%+v total=%d mode=%q err=%v", utcRows, utcTotal, utcMode, errUTC)
	}
	if utcRows[0].Day != "2026-12-01" || utcRows[0].Totals.Executions != 2 {
		t.Fatalf("unexpected UTC row: %+v", utcRows[0])
	}

	// Asia/Shanghai daily splits them cleanly across 2026-12-01 and 2026-12-02.
	shRows, shTotal, shMode, errSH := s.Rollups(Query{From: "2026-12-01", To: "2026-12-02", TZ: "Asia/Shanghai"})
	if errSH != nil || shTotal != 2 || len(shRows) != 2 || shMode != "events_tz" {
		t.Fatalf("unexpected Shanghai rollup: rows=%+v total=%d mode=%q err=%v", shRows, shTotal, shMode, errSH)
	}
	if shRows[0].Day != "2026-12-01" || shRows[0].Totals.Executions != 1 || shRows[0].PoolID != "pool-claude-max" {
		t.Fatalf("unexpected day1 Shanghai row: %+v", shRows[0])
	}
	if shRows[1].Day != "2026-12-02" || shRows[1].Totals.Executions != 1 {
		t.Fatalf("unexpected day2 Shanghai row: %+v", shRows[1])
	}

	// Hourly granularity in Asia/Shanghai reports hours 23 and 0.
	hrRows, hrTotal, hrMode, errHR := s.Rollups(Query{From: "2026-12-01", To: "2026-12-02", TZ: "Asia/Shanghai", Granularity: "hour"})
	if errHR != nil || hrTotal != 2 || hrMode != "events_tz" {
		t.Fatalf("unexpected hourly rollup: rows=%+v total=%d mode=%q err=%v", hrRows, hrTotal, hrMode, errHR)
	}
	if hrRows[0].Hour == nil || *hrRows[0].Hour != 23 || hrRows[1].Hour == nil || *hrRows[1].Hour != 0 {
		t.Fatalf("unexpected hourly buckets: %+v", hrRows)
	}

	// Invalid timezone and granularity must be rejected.
	if _, _, _, errBadTZ := s.Rollups(Query{TZ: "Not/A_Zone"}); errBadTZ == nil {
		t.Fatal("expected invalid timezone error")
	}
	if _, _, _, errBadGran := s.Rollups(Query{Granularity: "minute"}); errBadGran == nil {
		t.Fatal("expected invalid granularity error")
	}
}
