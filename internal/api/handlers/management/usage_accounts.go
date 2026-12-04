package management

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accounting"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (h *Handler) SetUsageAccounting(runtime *accounting.Runtime) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.usageAccounting = runtime
}

func (h *Handler) usageRuntime() *accounting.Runtime {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.usageAccounting
}

func usageJSON(c *gin.Context, fields gin.H) {
	c.Header("Cache-Control", "no-store")
	doc := ojson.NewDocString("{}")
	for name, value := range fields {
		if errSet := doc.Set(ojson.Escape(name), value); errSet != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "cannot encode usage response"})
			return
		}
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", doc.Bytes())
}

func usageStatusJSON(c *gin.Context, status accounting.Status) {
	usageJSON(c, gin.H{"enabled": status.Enabled, "available": status.Available, "currency": status.Currency, "started_at": status.StartedAt, "pending_events": status.Pending, "last_error": status.LastError, "price_error": status.PriceError, "price_version": status.PriceVersion, "price_fetched_at": status.PriceFetchedAt, "price_source": status.PriceSource, "coverage": status.Coverage})
}

func usageAccountQuery(c *gin.Context) (accounting.Query, error) {
	q := accounting.Query{From: c.Query("from"), To: c.Query("to"), Model: c.Query("model"), Provider: c.Query("provider"), Sort: c.DefaultQuery("sort", "output_usd"), Limit: 50}
	for _, raw := range []string{q.From, q.To} {
		if raw != "" {
			if _, errParse := time.Parse("2006-01-02", raw); errParse != nil {
				return q, fmt.Errorf("from and to must use YYYY-MM-DD (inclusive UTC dates)")
			}
		}
	}
	if q.From != "" && q.To != "" && q.From > q.To {
		return q, fmt.Errorf("from must not be later than to")
	}
	switch q.Sort {
	case "output_usd", "total_usd", "output_tokens", "last_seen":
	default:
		return q, fmt.Errorf("unsupported sort field")
	}
	for _, param := range []struct {
		name   string
		target *int
		max    int
	}{{"offset", &q.Offset, 1000000}, {"limit", &q.Limit, 200}} {
		if raw := c.Query(param.name); raw != "" {
			n, errParse := strconv.Atoi(raw)
			if errParse != nil || n < 0 || n > param.max || (param.name == "limit" && n == 0) {
				return q, fmt.Errorf("invalid %s", param.name)
			}
			*param.target = n
		}
	}
	return q, nil
}

func (h *Handler) GetUsageAccountingStatus(c *gin.Context) {
	if runtime := h.usageRuntime(); runtime != nil {
		usageStatusJSON(c, runtime.Status())
		return
	}
	usageStatusJSON(c, accounting.Status{})
}

func (h *Handler) accountingStore(c *gin.Context) *accounting.Store {
	runtime := h.usageRuntime()
	if runtime != nil {
		if store := runtime.Store(); store != nil {
			return store
		}
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "usage accounting is unavailable; enable observability.usage.accounting"})
	return nil
}

func (h *Handler) GetUsageAccounts(c *gin.Context) {
	q, errQuery := usageAccountQuery(c)
	if errQuery != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errQuery.Error()})
		return
	}
	store := h.accountingStore(c)
	if store == nil {
		return
	}
	items, total, errList := store.Accounts(q)
	if errList != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "cannot read usage accounts"})
		return
	}
	currency := store.Status().Currency
	if currency == "" {
		currency = "CNY"
	}
	usageJSON(c, gin.H{"items": items, "total": total, "offset": q.Offset, "limit": q.Limit, "currency": currency, "valuation": "Configured catalog pricing"})
}

func usageRollupQuery(c *gin.Context) (accounting.Query, error) {
	q := accounting.Query{
		From:        strings.TrimSpace(c.Query("from")),
		To:          strings.TrimSpace(c.Query("to")),
		Model:       strings.TrimSpace(c.Query("model")),
		Provider:    strings.TrimSpace(c.Query("provider")),
		TZ:          strings.TrimSpace(c.Query("tz")),
		Granularity: strings.ToLower(strings.TrimSpace(c.DefaultQuery("granularity", "day"))),
		Limit:       200,
	}
	for _, raw := range []string{q.From, q.To} {
		if raw != "" {
			if _, errParse := time.Parse("2006-01-02", raw); errParse != nil {
				return q, fmt.Errorf("from and to must use YYYY-MM-DD")
			}
		}
	}
	if q.From != "" && q.To != "" && q.From > q.To {
		return q, fmt.Errorf("from must not be later than to")
	}
	if q.Granularity != "day" && q.Granularity != "hour" {
		return q, fmt.Errorf("granularity must be day or hour")
	}
	if q.TZ != "" && !strings.EqualFold(q.TZ, "UTC") {
		if _, errLoc := time.LoadLocation(q.TZ); errLoc != nil {
			return q, fmt.Errorf("invalid tz")
		}
	}
	for _, param := range []struct {
		name   string
		target *int
		max    int
	}{{"offset", &q.Offset, 1000000}, {"limit", &q.Limit, 1000}} {
		if raw := c.Query(param.name); raw != "" {
			n, errParse := strconv.Atoi(raw)
			if errParse != nil || n < 0 || n > param.max || (param.name == "limit" && n == 0) {
				return q, fmt.Errorf("invalid %s", param.name)
			}
			*param.target = n
		}
	}
	return q, nil
}

// GetUsageDaily returns batched daily or hourly usage rollups across accounts,
// supporting IANA timezone bucketing (e.g., tz=Asia/Shanghai) to align with finance reporting.
func (h *Handler) GetUsageDaily(c *gin.Context) {
	q, errQuery := usageRollupQuery(c)
	if errQuery != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errQuery.Error()})
		return
	}
	store := h.accountingStore(c)
	if store == nil {
		return
	}
	items, total, tzMode, errList := store.Rollups(q)
	if errList != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "cannot read usage rollups"})
		return
	}
	currency := store.Status().Currency
	if currency == "" {
		currency = "CNY"
	}
	tz := q.TZ
	if tz == "" {
		tz = "UTC"
	}
	usageJSON(c, gin.H{
		"items":       items,
		"total":       total,
		"offset":      q.Offset,
		"limit":       q.Limit,
		"currency":    currency,
		"tz":          tz,
		"granularity": q.Granularity,
		"tz_mode":     tzMode,
	})
}

func (h *Handler) GetUsageAccount(c *gin.Context) {
	q, errQuery := usageAccountQuery(c)
	if errQuery != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errQuery.Error()})
		return
	}
	store := h.accountingStore(c)
	if store == nil {
		return
	}
	item, errGet := store.Account(c.Param("id"), q)
	if errors.Is(errGet, accounting.ErrAccountNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": errGet.Error()})
		return
	}
	if errGet != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "cannot read usage account"})
		return
	}
	usageJSON(c, gin.H{"account": item.Account, "daily": item.Daily, "models": item.Models})
}

func (h *Handler) GetUsageAccountRequests(c *gin.Context) {
	q, errQuery := usageAccountQuery(c)
	if errQuery != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errQuery.Error()})
		return
	}
	store := h.accountingStore(c)
	if store == nil {
		return
	}
	items, total, errList := store.Events(c.Param("id"), q)
	if errors.Is(errList, accounting.ErrAccountNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": errList.Error()})
		return
	}
	if errList != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "cannot read usage events"})
		return
	}
	usageJSON(c, gin.H{"items": items, "total": total, "offset": q.Offset, "limit": q.Limit})
}

func (h *Handler) RefreshUsagePrices(c *gin.Context) {
	runtime := h.usageRuntime()
	if runtime == nil || runtime.Store() == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "usage accounting unavailable"})
		return
	}
	if errRefresh := runtime.RefreshPrices(c.Request.Context()); errRefresh != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "price refresh failed; previous snapshot retained"})
		return
	}
	usageStatusJSON(c, runtime.Status())
}

func (h *Handler) PutUsagePrices(c *gin.Context) {
	runtime := h.usageRuntime()
	if runtime == nil || runtime.Store() == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "usage accounting unavailable"})
		return
	}
	payload, errRead := io.ReadAll(io.LimitReader(c.Request.Body, (4<<20)+1))
	if errRead != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read pricing payload"})
		return
	}
	if len(payload) > 4<<20 {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "pricing payload exceeds 4 MiB"})
		return
	}
	if errInstall := runtime.InstallPrices(payload, "api:push"); errInstall != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errInstall.Error()})
		return
	}
	usageStatusJSON(c, runtime.Status())
}

func (h *Handler) lookupAuthUsageAccounting(auths []*coreauth.Auth) (map[string]accounting.Account, string) {
	runtime := h.usageRuntime()
	if runtime == nil || runtime.Store() == nil || len(auths) == 0 {
		return nil, ""
	}
	_ = runtime.EnsureAccounts(auths)
	accounts, currency, errLookup := runtime.LookupAccounts(auths)
	if errLookup != nil {
		return nil, currency
	}
	return accounts, currency
}

func buildUsageAccountingPayload(auth *coreauth.Auth, accounts map[string]accounting.Account, defaultCurrency string) gin.H {
	if auth == nil || len(accounts) == 0 {
		return nil
	}
	account, ok := accounts[accounting.AuthLookupKey(auth)]
	if !ok {
		return nil
	}
	currency := strings.TrimSpace(account.Currency)
	if currency == "" {
		currency = strings.TrimSpace(defaultCurrency)
	}
	if currency == "" {
		currency = "CNY"
	}
	totalCost := strings.TrimSpace(account.Totals.TotalUSD)
	if totalCost == "" {
		totalCost = "0"
	}
	outputCost := strings.TrimSpace(account.Totals.OutputUSD)
	if outputCost == "" {
		outputCost = "0"
	}
	payload := gin.H{
		"account_uid":          account.ID,
		"currency":             currency,
		"total_cost":           totalCost,
		"output_cost":          outputCost,
		"executions":           account.Totals.Executions,
		"success":              account.Totals.Success,
		"failed":               account.Totals.Failed,
		"input_tokens":         account.Totals.InputTokens,
		"output_tokens":        account.Totals.OutputTokens,
		"reasoning_tokens":     account.Totals.ReasoningTokens,
		"cache_read_tokens":    account.Totals.CacheReadTokens,
		"cache_write_tokens":   account.Totals.CacheWriteTokens,
		"priced_events":        account.Totals.Priced,
		"partial_events":       account.Totals.Partial,
		"unpriced_events":      account.Totals.Unpriced,
		"missing_usage_events": account.Totals.MissingUsage,
	}
	if !account.AddedAt.IsZero() {
		payload["added_at"] = account.AddedAt.UTC().Format(time.RFC3339)
	}
	if !account.FirstSeen.IsZero() {
		payload["first_seen"] = account.FirstSeen.UTC().Format(time.RFC3339)
	}
	if !account.LastSeen.IsZero() {
		payload["last_seen"] = account.LastSeen.UTC().Format(time.RFC3339)
	}
	return payload
}
