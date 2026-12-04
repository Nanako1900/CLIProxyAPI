package accounting

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

const (
	defaultPriceRefreshInterval = time.Hour
	defaultInitialRefreshDelay  = 5 * time.Second
)

// Runtime owns one server's ledger. It never installs a process-global recorder.
type Runtime struct {
	mu                  sync.RWMutex
	store               *Store
	cfg                 config.UsageAccountingConfig
	path                string
	lastError           string
	closed              bool
	ctx                 context.Context
	cancel              context.CancelFunc
	wake                chan struct{}
	done                chan struct{}
	refreshMu           sync.Mutex
	client              *http.Client
	initialRefreshDelay time.Duration
}

func NewRuntime(cfg *config.Config) *Runtime {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runtime{
		ctx:                 ctx,
		cancel:              cancel,
		wake:                make(chan struct{}, 1),
		done:                make(chan struct{}),
		client:              &http.Client{},
		initialRefreshDelay: defaultInitialRefreshDelay,
	}
	r.Configure(cfg)
	go r.run(ctx)
	return r
}

func (r *Runtime) Configure(cfg *config.Config) {
	if cfg == nil {
		return
	}
	c := cfg.UsageAccounting
	enabled := c.IsEnabled()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	diagnostic := ""
	if cfg.Home.Enabled || home.Current() != nil {
		disabled := false
		c.Enabled = &disabled
		if enabled {
			diagnostic = "Home mode requires accounting in the Home control plane"
		}
		r.cfg = c
		r.lastError = diagnostic
		if r.store != nil {
			r.store.Configure(c)
		}
		return
	}
	path := strings.TrimSpace(c.Path)
	if path == "" {
		if strings.TrimSpace(cfg.AuthDir) == "" {
			r.cfg = c
			r.lastError = "usage ledger path requires auth-dir or explicit path"
			return
		}
		path = filepath.Join(cfg.AuthDir, "usage.db")
	}
	resolved, errResolve := filepath.Abs(path)
	if errResolve != nil {
		r.lastError = "cannot resolve usage ledger path"
		return
	}
	if r.store != nil {
		if resolved != r.path {
			r.lastError = "changing the usage ledger path requires a restart"
			return
		}
		r.cfg = c
		r.store.Configure(c)
	} else {
		r.cfg = c
		if !enabled {
			if _, errStat := os.Stat(resolved); errStat != nil {
				r.lastError = diagnostic
				return
			}
		}
		store, errOpen := Open(resolved, c)
		if errOpen != nil {
			r.lastError = "cannot open usage ledger"
			log.WithError(errOpen).Error("usage accounting initialization failed")
			return
		}
		r.store = store
		r.path = resolved
	}
	r.lastError = diagnostic
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *Runtime) Store() *Store { r.mu.RLock(); defer r.mu.RUnlock(); return r.store }

func (r *Runtime) Record(ctx context.Context, record usage.Record) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.cfg.IsEnabled() || r.closed || home.Current() != nil {
		return nil
	}
	if r.store == nil {
		return fmt.Errorf("usage accounting unavailable")
	}
	return r.store.Record(ctx, record)
}

// EnsureAccounts initializes durable AddedAt records for the provided credentials.
func (r *Runtime) EnsureAccounts(auths []*cliproxyauth.Auth) error {
	r.mu.RLock()
	store := r.store
	enabled := r.cfg.IsEnabled()
	closed := r.closed
	r.mu.RUnlock()
	if store == nil || !enabled || closed || home.Current() != nil {
		return nil
	}
	return store.EnsureAccounts(auths)
}

// LookupAccounts resolves persisted spending snapshots for the provided credentials.
func (r *Runtime) LookupAccounts(auths []*cliproxyauth.Auth) (map[string]Account, string, error) {
	r.mu.RLock()
	store := r.store
	closed := r.closed
	r.mu.RUnlock()
	if store == nil || closed {
		return map[string]Account{}, "CNY", nil
	}
	return store.LookupAccounts(auths)
}

func (r *Runtime) Status() Status {
	r.mu.RLock()
	defer r.mu.RUnlock()
	status := Status{Enabled: r.cfg.IsEnabled(), Currency: "CNY", Coverage: "Observed usage valued against configured catalog; unlisted models are unpriced"}
	if r.store != nil {
		status = r.store.Status()
	}
	if r.lastError != "" {
		status.LastError = r.lastError
	}
	return status
}

// InstallPrices validates and installs a caller-provided pricing payload into the ledger.
func (r *Runtime) InstallPrices(payload []byte, source string) error {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	r.mu.RLock()
	store := r.store
	closed := r.closed
	r.mu.RUnlock()
	if store == nil || closed {
		return fmt.Errorf("usage ledger unavailable")
	}
	if len(payload) == 0 {
		return fmt.Errorf("pricing payload is empty")
	}
	if len(payload) > 4<<20 {
		return fmt.Errorf("pricing payload exceeds 4 MiB")
	}
	if strings.TrimSpace(source) == "" {
		source = "api:push"
	}
	return store.InstallPrices(payload, source)
}

func (r *Runtime) RefreshPrices(ctx context.Context) error {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(r.ctx, cancel)
	defer func() { stop(); cancel() }()
	r.mu.RLock()
	store := r.store
	source := strings.TrimSpace(r.cfg.Pricing.SourceURL)
	closed := r.closed
	r.mu.RUnlock()
	if store == nil || closed {
		return fmt.Errorf("usage ledger unavailable")
	}
	if source == "" {
		source = DefaultPriceURL
	}
	parsed, errParse := url.Parse(source)
	if errParse != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return fmt.Errorf("invalid pricing source URL")
	}
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if errRequest != nil {
		return errRequest
	}
	response, errFetch := r.client.Do(req)
	if errFetch == nil {
		defer func() {
			if errClose := response.Body.Close(); errClose != nil {
				log.WithError(errClose).Debug("close pricing response")
			}
		}()
		if response.StatusCode != http.StatusOK {
			errFetch = fmt.Errorf("pricing source returned status %d", response.StatusCode)
		} else {
			payload, errRead := io.ReadAll(io.LimitReader(response.Body, (4<<20)+1))
			if errRead != nil {
				errFetch = errRead
			} else if len(payload) > 4<<20 {
				errFetch = fmt.Errorf("pricing source exceeds 4 MiB")
			} else {
				errFetch = store.InstallPrices(payload, source)
			}
		}
	}
	if errFetch != nil {
		store.mu.Lock()
		store.priceError = "price refresh failed; previous snapshot retained"
		store.mu.Unlock()
		return fmt.Errorf("refresh pricing: %w", errFetch)
	}
	return nil
}

func (r *Runtime) run(ctx context.Context) {
	defer close(r.done)
	initialAttempted := false
	for {
		r.mu.RLock()
		raw := r.cfg.Pricing.RefreshInterval
		enabled := r.cfg.IsEnabled()
		store := r.store
		r.mu.RUnlock()
		interval := defaultPriceRefreshInterval
		if parsed, errParse := time.ParseDuration(raw); errParse == nil && parsed >= time.Minute {
			interval = parsed
		}
		if enabled && store != nil && !initialAttempted {
			initialAttempted = true
			status := store.Status()
			if strings.HasPrefix(status.PriceSource, "builtin:") || time.Since(status.PriceFetchedAt) >= interval {
				r.mu.RLock()
				delay := r.initialRefreshDelay
				r.mu.RUnlock()
				if delay > 0 {
					initTimer := time.NewTimer(delay)
					select {
					case <-ctx.Done():
						initTimer.Stop()
						return
					case <-initTimer.C:
					}
				}
				if errRefresh := r.RefreshPrices(ctx); errRefresh != nil && ctx.Err() == nil {
					log.WithError(errRefresh).Debug("initial usage price refresh failed; retaining snapshot")
				}
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-r.wake:
			timer.Stop()
			continue
		case <-timer.C:
			if enabled {
				if errRefresh := r.RefreshPrices(ctx); errRefresh != nil && ctx.Err() == nil {
					log.WithError(errRefresh).Warn("usage price refresh failed")
				}
			}
		}
	}
}

func (r *Runtime) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.cancel()
	store := r.store
	r.mu.Unlock()
	<-r.done
	// Wait for an administrative refresh before closing its target database.
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	if store != nil {
		return store.Close()
	}
	return nil
}
