package accounting

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
	"go.etcd.io/bbolt"
)

var bucketNames = []string{"meta", "identities", "accounts", "events", "dedup", "pending", "daily", "prices", "account-events"}

const legacyBuiltinPriceSource = "builtin:https://basellm.github.io/llm-metadata/api/newapi/ratio_config-v1-base.json"

type Store struct {
	mu         sync.RWMutex
	db         *bbolt.DB
	path       string
	cfg        config.UsageAccountingConfig
	current    PriceSnapshot
	compiled   map[string]map[string]priceRule
	started    time.Time
	lastError  string
	priceError string
	wake       chan struct{}
	stop       chan struct{}
	done       chan struct{}
	closeOnce  sync.Once
	nowFunc    func() time.Time
}

func encode(value any) ([]byte, error) {
	var b bytes.Buffer
	if errEncode := gob.NewEncoder(&b).Encode(value); errEncode != nil {
		return nil, errEncode
	}
	return b.Bytes(), nil
}

func decode(data []byte, value any) error {
	if len(data) == 0 {
		return fmt.Errorf("missing ledger value")
	}
	return gob.NewDecoder(bytes.NewReader(data)).Decode(value)
}

func put(bucket *bbolt.Bucket, key string, value any) error {
	payload, errEncode := encode(value)
	if errEncode != nil {
		return errEncode
	}
	return bucket.Put([]byte(key), payload)
}

func Open(path string, cfg config.UsageAccountingConfig) (*Store, error) {
	if errValidate := cfg.Validate(); errValidate != nil {
		return nil, errValidate
	}
	if errMkdir := os.MkdirAll(filepath.Dir(path), 0700); errMkdir != nil {
		return nil, fmt.Errorf("create usage ledger directory: %w", errMkdir)
	}
	// A separate ledger file avoids the general KV store's TTL and lifecycle rules.
	db, errOpen := bbolt.Open(path, 0600, &bbolt.Options{Timeout: time.Second})
	if errOpen != nil {
		return nil, fmt.Errorf("open usage ledger: %w", errOpen)
	}
	s := &Store{db: db, path: path, cfg: cfg, compiled: make(map[string]map[string]priceRule), wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}), nowFunc: time.Now}
	errInit := db.Update(func(tx *bbolt.Tx) error {
		for _, name := range bucketNames {
			if _, errBucket := tx.CreateBucketIfNotExists([]byte(name)); errBucket != nil {
				return errBucket
			}
		}
		meta := tx.Bucket([]byte("meta"))
		if version := meta.Get([]byte("schema")); len(version) > 0 && string(version) != "1" {
			return fmt.Errorf("unsupported usage ledger schema")
		}
		if errPut := meta.Put([]byte("schema"), []byte("1")); errPut != nil {
			return errPut
		}
		if raw := meta.Get([]byte("started")); len(raw) > 0 {
			if errDecode := decode(raw, &s.started); errDecode != nil {
				return errDecode
			}
		} else {
			s.started = s.nowFunc().UTC()
			if errPut := put(meta, "started", s.started); errPut != nil {
				return errPut
			}
		}
		if version := meta.Get([]byte("price")); len(version) > 0 {
			if errDecode := decode(tx.Bucket([]byte("prices")).Get(version), &s.current); errDecode != nil {
				return errDecode
			}
			// Upgrade ledgers still pinned to the previous legacy builtin catalog
			// to the embedded MeowAPI catalog while keeping old snapshots intact.
			if s.current.Source != legacyBuiltinPriceSource {
				return nil
			}
		}
		snapshot, rules, errParse := parsePrices(builtinPrices, "builtin:"+DefaultPriceURL, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
		if errParse != nil {
			return errParse
		}
		s.current = snapshot
		s.compiled[snapshot.Version] = rules
		if errPut := put(tx.Bucket([]byte("prices")), snapshot.Version, snapshot); errPut != nil {
			return errPut
		}
		return meta.Put([]byte("price"), []byte(snapshot.Version))
	})
	if errInit != nil {
		if errClose := db.Close(); errClose != nil {
			log.WithError(errClose).Error("close uninitialized usage ledger")
		}
		return nil, fmt.Errorf("initialize usage ledger: %w", errInit)
	}
	go s.run()
	s.signal()
	return s, nil
}

func (s *Store) Configure(cfg config.UsageAccountingConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
}

func (s *Store) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Store) Record(_ context.Context, record usage.Record) error {
	if !usage.GenerateEnabled(record.Generate) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil || !s.cfg.IsEnabled() {
		return nil
	}
	if strings.TrimSpace(record.RequestID) == "" {
		return fmt.Errorf("usage event has no execution ID")
	}
	now := s.nowFunc().UTC()
	detail := usage.EnsureTokenBreakdownForProvider(record.Detail, record.Provider, record.ExecutorType)
	params := make(map[string]bool, len(record.PricingParams))
	for k, v := range record.PricingParams {
		if k == "enable_thinking" {
			params[k] = v
		}
	}
	event := Event{
		ID:                record.RequestID,
		ParentExecutionID: record.ParentExecutionID,
		TraceID:           record.TraceID,
		AuthID:            record.AuthID,
		AuthIndex:         record.AuthIndex,
		Provider:          record.Provider,
		PoolID:            record.PoolID,
		Model:             record.Model,
		Alias:             record.Alias,
		UpstreamModel:     record.UpstreamModel,
		ResponseModel:     record.ResponseModel,
		RequestedAt:       record.RequestedAt,
		RecordedAt:        now,
		Failed:            record.Failed,
		Stream:            record.Stream,
		Tokens:            detail.TokenBreakdown,
		PricingParams:     params,
		ServiceTier:       record.ResponseServiceTier,
	}
	if event.RequestedAt.IsZero() {
		event.RequestedAt = now
	}
	event.RequestedAt = event.RequestedAt.UTC()
	event.UsageReported = detail.Reported || detail.TokenBreakdown.TotalTokens > 0
	event.PricingModel = strings.TrimSpace(record.ResponseModel)
	if event.PricingModel == "" {
		event.PricingModel = strings.TrimSpace(record.UpstreamModel)
	}
	if event.PricingModel == "" {
		event.PricingModel = strings.TrimSpace(record.Model)
	}
	if alias := s.cfg.ModelAliases[event.PricingModel]; strings.TrimSpace(alias) != "" {
		event.PricingModel = strings.TrimSpace(alias)
	} else if trimmed := strings.TrimPrefix(event.PricingModel, "models/"); trimmed != event.PricingModel {
		if aliasTrimmed := s.cfg.ModelAliases[trimmed]; strings.TrimSpace(aliasTrimmed) != "" {
			event.PricingModel = strings.TrimSpace(aliasTrimmed)
		}
	}
	event.Cache1h = ptrValue(detail.CacheCreation1hTokens)
	event.Cache12h = ptrValue(detail.CacheCreation12hTokens)
	if detail.CacheDetails != nil {
		if detail.CacheCreation1hTokens == nil {
			event.Cache1h = ptrValue(detail.CacheDetails.Ephemeral1hInputTokens)
		}
		if detail.CacheCreation12hTokens == nil {
			event.Cache12h = ptrValue(detail.CacheDetails.Ephemeral12hInputTokens)
		}
	}
	event.AudioInput = ptrValue(detail.AudioInputTokens)
	event.AudioOutput = ptrValue(detail.AudioOutputTokens)
	event.ImageInput = ptrValue(detail.ImageInputTokens)
	event.ImageCacheRead = ptrValue(detail.CachedImageTokens)
	event.ImageOutput = ptrValue(detail.ImageOutputTokens)
	event.ImageCount = ptrValue(detail.ImageCount)
	event.Valuation = Valuation{Status: "pending", Currency: s.current.EffectiveCurrency(), PriceVersion: s.current.Version}
	identityKey := IdentityKey(record.Provider, record.AccountKey, record.AuthID, record.AuthIndex, s.cfg.AccountBindings)
	errCommit := s.db.Update(func(tx *bbolt.Tx) error {
		if tx.Bucket([]byte("dedup")).Get([]byte(event.ID)) != nil {
			return nil
		}
		identities := tx.Bucket([]byte("identities"))
		accounts := tx.Bucket([]byte("accounts"))
		var account Account
		if id := identities.Get([]byte(identityKey)); id != nil {
			if errDecode := decode(accounts.Get(id), &account); errDecode != nil {
				return errDecode
			}
		} else {
			account = Account{
				ID:        uuid.NewString(),
				Provider:  strings.ToLower(strings.TrimSpace(record.Provider)),
				AddedAt:   now,
				FirstSeen: now,
				Currency:  s.current.EffectiveCurrency(),
				Label:     strings.TrimSpace(record.AccountLabel),
				Totals:    Totals{OutputUSD: "0", TotalUSD: "0"},
			}
			if account.Label == "" {
				account.Label = record.Provider + " account"
			}
			if errPut := identities.Put([]byte(identityKey), []byte(account.ID)); errPut != nil {
				return errPut
			}
		}
		if account.AddedAt.IsZero() {
			if !account.FirstSeen.IsZero() {
				account.AddedAt = account.FirstSeen
			} else {
				account.AddedAt = now
			}
		}
		if account.FirstSeen.IsZero() {
			account.FirstSeen = now
		}
		if account.Currency == "" {
			account.Currency = s.current.EffectiveCurrency()
		}
		if record.AccountLabel != "" {
			account.Label = record.AccountLabel
		}
		account.AuthIndex = record.AuthIndex
		account.LastSeen = now
		event.AccountID = account.ID
		if errPut := put(accounts, account.ID, account); errPut != nil {
			return errPut
		}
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
	if errCommit != nil {
		s.lastError = "usage event commit failed"
		return fmt.Errorf("commit usage event: %w", errCommit)
	}
	s.signal()
	return nil
}

// authLookupKey returns a deterministic per-request map key for a credential.
func authLookupKey(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if id := strings.TrimSpace(auth.ID); id != "" {
		return "id:" + id
	}
	if idx := strings.TrimSpace(auth.Index); idx != "" {
		return "idx:" + idx
	}
	return ""
}

// AuthLookupKey exposes the lookup key used by LookupAccounts.
func AuthLookupKey(auth *cliproxyauth.Auth) string {
	return authLookupKey(auth)
}

func earliestNonZero(times ...time.Time) time.Time {
	var best time.Time
	for _, ts := range times {
		if ts.IsZero() {
			continue
		}
		u := ts.UTC()
		if best.IsZero() || u.Before(best) {
			best = u
		}
	}
	return best
}

// EnsureAccounts persists an initial account record and durable AddedAt timestamp
// for any credential not yet recorded in the ledger, without modifying auth files.
func (s *Store) EnsureAccounts(auths []*cliproxyauth.Auth) error {
	if len(auths) == 0 {
		return nil
	}
	s.mu.RLock()
	if s.db == nil || !s.cfg.IsEnabled() {
		s.mu.RUnlock()
		return nil
	}
	bindings := s.cfg.AccountBindings
	type candidate struct {
		auth        *cliproxyauth.Auth
		identityKey string
		label       string
	}
	candidates := make([]candidate, 0, len(auths))
	seenKeys := make(map[string]struct{}, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		auth.EnsureIndex()
		accountKey, label := IdentityForAuth(auth)
		identityKey := IdentityKey(auth.Provider, accountKey, auth.ID, auth.Index, bindings)
		if _, dup := seenKeys[identityKey]; dup {
			continue
		}
		seenKeys[identityKey] = struct{}{}
		candidates = append(candidates, candidate{auth: auth, identityKey: identityKey, label: label})
	}
	needsWrite := false
	errCheck := s.db.View(func(tx *bbolt.Tx) error {
		identities := tx.Bucket([]byte("identities"))
		accounts := tx.Bucket([]byte("accounts"))
		for _, c := range candidates {
			id := identities.Get([]byte(c.identityKey))
			if id == nil {
				needsWrite = true
				return nil
			}
			var existing Account
			if errDecode := decode(accounts.Get(id), &existing); errDecode != nil || existing.AddedAt.IsZero() || existing.Currency == "" {
				needsWrite = true
				return nil
			}
		}
		return nil
	})
	s.mu.RUnlock()
	if errCheck != nil {
		return errCheck
	}
	if !needsWrite {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil || !s.cfg.IsEnabled() {
		return nil
	}
	now := s.nowFunc().UTC()
	currency := s.current.EffectiveCurrency()
	currentBindings := s.cfg.AccountBindings
	return s.db.Update(func(tx *bbolt.Tx) error {
		identities := tx.Bucket([]byte("identities"))
		accounts := tx.Bucket([]byte("accounts"))
		seenWrite := make(map[string]struct{}, len(auths))
		for _, auth := range auths {
			if auth == nil {
				continue
			}
			auth.EnsureIndex()
			accountKey, label := IdentityForAuth(auth)
			identityKey := IdentityKey(auth.Provider, accountKey, auth.ID, auth.Index, currentBindings)
			if _, dup := seenWrite[identityKey]; dup {
				continue
			}
			seenWrite[identityKey] = struct{}{}
			id := identities.Get([]byte(identityKey))
			if id == nil {
				addedAt := earliestNonZero(auth.CreatedAt, now)
				resolvedLabel := strings.TrimSpace(label)
				if resolvedLabel == "" {
					resolvedLabel = strings.TrimSpace(auth.FileName)
				}
				if resolvedLabel == "" {
					resolvedLabel = strings.TrimSpace(auth.ID)
				}
				if resolvedLabel == "" {
					resolvedLabel = strings.ToLower(strings.TrimSpace(auth.Provider)) + " account"
				}
				account := Account{
					ID:        uuid.NewString(),
					Provider:  strings.ToLower(strings.TrimSpace(auth.Provider)),
					Label:     resolvedLabel,
					AuthIndex: auth.Index,
					Currency:  currency,
					AddedAt:   addedAt,
					Totals:    Totals{OutputUSD: "0", TotalUSD: "0"},
				}
				if errPut := identities.Put([]byte(identityKey), []byte(account.ID)); errPut != nil {
					return errPut
				}
				if errPut := put(accounts, account.ID, account); errPut != nil {
					return errPut
				}
				continue
			}
			var existing Account
			if errDecode := decode(accounts.Get(id), &existing); errDecode != nil {
				return errDecode
			}
			changed := false
			if existing.AddedAt.IsZero() {
				existing.AddedAt = earliestNonZero(auth.CreatedAt, existing.FirstSeen, now)
				changed = true
			}
			if existing.Currency == "" {
				existing.Currency = currency
				changed = true
			}
			if existing.AuthIndex == "" && auth.Index != "" {
				existing.AuthIndex = auth.Index
				changed = true
			}
			if changed {
				if errPut := put(accounts, existing.ID, existing); errPut != nil {
					return errPut
				}
			}
		}
		return nil
	})
}

// LookupAccounts resolves persisted account spending totals for a batch of credentials
// in a single read-only bbolt transaction.
func (s *Store) LookupAccounts(auths []*cliproxyauth.Auth) (map[string]Account, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	currency := s.current.EffectiveCurrency()
	if s.db == nil || len(auths) == 0 {
		return map[string]Account{}, currency, nil
	}
	results := make(map[string]Account, len(auths))
	errView := s.db.View(func(tx *bbolt.Tx) error {
		identities := tx.Bucket([]byte("identities"))
		accounts := tx.Bucket([]byte("accounts"))
		for _, auth := range auths {
			if auth == nil {
				continue
			}
			key := authLookupKey(auth)
			if key == "" {
				continue
			}
			auth.EnsureIndex()
			accountKey, _ := IdentityForAuth(auth)
			identityKey := IdentityKey(auth.Provider, accountKey, auth.ID, auth.Index, s.cfg.AccountBindings)
			id := identities.Get([]byte(identityKey))
			if id == nil {
				continue
			}
			var account Account
			if errDecode := decode(accounts.Get(id), &account); errDecode != nil {
				return errDecode
			}
			if account.Currency == "" {
				account.Currency = currency
			}
			results[key] = account
		}
		return nil
	})
	if errView != nil {
		return nil, currency, errView
	}
	return results, currency, nil
}

func ptrValue(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func (s *Store) run() {
	defer close(s.done)
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-s.wake:
			if errProcess := s.ProcessPending(); errProcess != nil {
				log.WithError(errProcess).Error("usage accounting projection failed")
			}
		case <-ticker.C:
			if errPrune := s.Prune(); errPrune != nil {
				log.WithError(errPrune).Error("usage accounting retention failed")
			}
		case <-s.stop:
			if errProcess := s.ProcessPending(); errProcess != nil {
				log.WithError(errProcess).Error("usage accounting shutdown projection failed")
			}
			return
		}
	}
}

// ProcessPending is also a deterministic synchronization point for callers and tests.
func (s *Store) ProcessPending() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	for {
		processed := 0
		errProcess := s.db.Update(func(tx *bbolt.Tx) error {
			pending := tx.Bucket([]byte("pending"))
			cursor := pending.Cursor()
			for key, _ := cursor.First(); key != nil && processed < 128; key, _ = cursor.Next() {
				var event Event
				if errDecode := decode(tx.Bucket([]byte("events")).Get(key), &event); errDecode != nil {
					return errDecode
				}
				var snapshot PriceSnapshot
				if errDecode := decode(tx.Bucket([]byte("prices")).Get([]byte(event.Valuation.PriceVersion)), &snapshot); errDecode != nil {
					return errDecode
				}
				rules := s.compiled[snapshot.Version]
				if rules == nil {
					rules = make(map[string]priceRule, len(snapshot.Expressions))
					for model, source := range snapshot.Expressions {
						expr, refs, errCompile := compileExpression(source)
						rules[model] = priceRule{expr: expr, refs: refs, err: errCompile}
					}
					if len(s.compiled) >= 8 {
						s.compiled = make(map[string]map[string]priceRule)
					}
					s.compiled[snapshot.Version] = rules
				}
				event.Valuation = priceEvent(event, snapshot, rules, s.cfg.ChannelGroups)
				if event.Valuation.Model != "" {
					event.PricingModel = event.Valuation.Model
				}
				var account Account
				accounts := tx.Bucket([]byte("accounts"))
				if errDecode := decode(accounts.Get([]byte(event.AccountID)), &account); errDecode != nil {
					return errDecode
				}
				account.Currency = snapshot.EffectiveCurrency()
				if errTotal := account.Totals.addEvent(event); errTotal != nil {
					return errTotal
				}
				if errPut := put(accounts, account.ID, account); errPut != nil {
					return errPut
				}
				day := event.RequestedAt.Format("2006-01-02")
				dailyKey := event.AccountID + "\x00" + day + "\x00" + event.PricingModel
				daily := DailyTotal{AccountID: event.AccountID, Day: day, Model: event.PricingModel}
				if raw := tx.Bucket([]byte("daily")).Get([]byte(dailyKey)); raw != nil {
					if errDecode := decode(raw, &daily); errDecode != nil {
						return errDecode
					}
				}
				if errTotal := daily.Totals.addEvent(event); errTotal != nil {
					return errTotal
				}
				if errPut := put(tx.Bucket([]byte("daily")), dailyKey, daily); errPut != nil {
					return errPut
				}
				if errPut := put(tx.Bucket([]byte("events")), event.ID, event); errPut != nil {
					return errPut
				}
				if errDelete := cursor.Delete(); errDelete != nil {
					return errDelete
				}
				processed++
			}
			return nil
		})
		if errProcess != nil {
			s.lastError = "usage projection failed"
			return fmt.Errorf("project usage events: %w", errProcess)
		}
		if processed < 128 {
			return nil
		}
	}
}

func (s *Store) InstallPrices(payload []byte, source string) error {
	snapshot, rules, errParse := parsePrices(payload, source, s.nowFunc().UTC())
	if errParse != nil {
		return errParse
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return fmt.Errorf("usage ledger is closed")
	}
	errInstall := s.db.Update(func(tx *bbolt.Tx) error {
		if errPut := put(tx.Bucket([]byte("prices")), snapshot.Version, snapshot); errPut != nil {
			return errPut
		}
		return tx.Bucket([]byte("meta")).Put([]byte("price"), []byte(snapshot.Version))
	})
	if errInstall != nil {
		return errInstall
	}
	s.current = snapshot
	s.compiled[snapshot.Version] = rules
	s.priceError = ""
	return nil
}

func (s *Store) Prune() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	days := s.cfg.DetailRetentionDays
	if days == 0 {
		days = 30
	}
	cutoff := s.nowFunc().UTC().AddDate(0, 0, -days)
	return s.db.Update(func(tx *bbolt.Tx) error {
		cursor := tx.Bucket([]byte("events")).Cursor()
		for key, raw := cursor.First(); key != nil; key, raw = cursor.Next() {
			var event Event
			if errDecode := decode(raw, &event); errDecode != nil {
				return errDecode
			}
			if event.RecordedAt.Before(cutoff) && tx.Bucket([]byte("pending")).Get(key) == nil {
				if errDelete := tx.Bucket([]byte("account-events")).Delete([]byte(eventIndexKey(event))); errDelete != nil {
					return errDelete
				}
				if errDelete := cursor.Delete(); errDelete != nil {
					return errDelete
				}
			}
		}
		return nil
	})
}

func (s *Store) Status() Status {
	s.mu.RLock()
	defer s.mu.RUnlock()
	status := Status{
		Enabled:        s.cfg.IsEnabled(),
		Available:      s.db != nil,
		Currency:       s.current.EffectiveCurrency(),
		StartedAt:      s.started,
		LastError:      s.lastError,
		PriceError:     s.priceError,
		PriceVersion:   s.current.Version,
		PriceFetchedAt: s.current.FetchedAt,
		PriceSource:    s.current.Source,
		Coverage:       "Observed usage valued against configured catalog; unlisted models are unpriced",
	}
	if s.db != nil {
		if errView := s.db.View(func(tx *bbolt.Tx) error { status.Pending = tx.Bucket([]byte("pending")).Stats().KeyN; return nil }); errView != nil {
			status.LastError = "usage ledger read failed"
		}
	}
	return status
}

func (s *Store) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		// Stop accepting events before draining and closing the database.
		s.mu.Lock()
		disabled := false
		s.cfg.Enabled = &disabled
		s.mu.Unlock()
		close(s.stop)
		<-s.done
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.db != nil {
			closeErr = s.db.Close()
			s.db = nil
		}
	})
	return closeErr
}

func eventIndexKey(e Event) string {
	return e.AccountID + "\x00" + e.RequestedAt.UTC().Format("20060102T150405.000000000Z") + "\x00" + e.ID
}
