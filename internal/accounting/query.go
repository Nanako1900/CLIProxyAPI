package accounting

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"go.etcd.io/bbolt"
)

func dayMatches(day string, q Query) bool {
	return (q.From == "" || day >= q.From) && (q.To == "" || day <= q.To)
}

func pageBounds(length int, q Query) (int, int) {
	start := max(0, min(q.Offset, length))
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	return start, min(start+limit, length)
}

func (s *Store) Accounts(q Query) ([]Account, int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]Account, 0)
	if s.db == nil {
		return items, 0, fmt.Errorf("usage ledger unavailable")
	}
	errView := s.db.View(func(tx *bbolt.Tx) error {
		filtered := q.From != "" || q.To != "" || q.Model != ""
		totals := make(map[string]Totals)
		if filtered {
			if errEach := tx.Bucket([]byte("daily")).ForEach(func(_, raw []byte) error {
				var row DailyTotal
				if errDecode := decode(raw, &row); errDecode != nil {
					return errDecode
				}
				if !dayMatches(row.Day, q) || (q.Model != "" && q.Model != row.Model) {
					return nil
				}
				total := totals[row.AccountID]
				if errTotal := total.merge(row.Totals); errTotal != nil {
					return errTotal
				}
				totals[row.AccountID] = total
				return nil
			}); errEach != nil {
				return errEach
			}
		}
		return tx.Bucket([]byte("accounts")).ForEach(func(_, raw []byte) error {
			var account Account
			if errDecode := decode(raw, &account); errDecode != nil {
				return errDecode
			}
			if q.Provider != "" && account.Provider != q.Provider {
				return nil
			}
			if filtered {
				total, ok := totals[account.ID]
				if !ok {
					return nil
				}
				account.Totals = total
			}
			items = append(items, account)
			return nil
		})
	})
	if errView != nil {
		return nil, 0, errView
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		switch q.Sort {
		case "output_usd", "total_usd":
			x, y := a.Totals.OutputUSD, b.Totals.OutputUSD
			if q.Sort == "total_usd" {
				x, y = a.Totals.TotalUSD, b.Totals.TotalUSD
			}
			xr, okX := new(big.Rat).SetString(x)
			yr, okY := new(big.Rat).SetString(y)
			if okX && okY && xr.Cmp(yr) != 0 {
				return xr.Cmp(yr) > 0
			}
		case "output_tokens":
			if a.Totals.OutputTokens != b.Totals.OutputTokens {
				return a.Totals.OutputTokens > b.Totals.OutputTokens
			}
		default:
			if !a.LastSeen.Equal(b.LastSeen) {
				return a.LastSeen.After(b.LastSeen)
			}
		}
		return a.ID < b.ID
	})
	total := len(items)
	start, end := pageBounds(total, q)
	return items[start:end], total, nil
}

type AccountDetail struct {
	Account Account           `json:"account"`
	Daily   []DailyTotal      `json:"daily"`
	Models  map[string]Totals `json:"models"`
}

var ErrAccountNotFound = fmt.Errorf("usage account not found")

func (s *Store) Account(id string, q Query) (AccountDetail, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := AccountDetail{Daily: make([]DailyTotal, 0), Models: make(map[string]Totals)}
	if s.db == nil {
		return result, fmt.Errorf("usage ledger unavailable")
	}
	errView := s.db.View(func(tx *bbolt.Tx) error {
		data := tx.Bucket([]byte("accounts")).Get([]byte(id))
		if data == nil {
			return ErrAccountNotFound
		}
		if errDecode := decode(data, &result.Account); errDecode != nil {
			return errDecode
		}
		filtered := Totals{OutputUSD: "0", TotalUSD: "0"}
		cursor := tx.Bucket([]byte("daily")).Cursor()
		prefix := id + "\x00"
		for key, raw := cursor.Seek([]byte(prefix)); key != nil && strings.HasPrefix(string(key), prefix); key, raw = cursor.Next() {
			var row DailyTotal
			if errDecode := decode(raw, &row); errDecode != nil {
				return errDecode
			}
			if !dayMatches(row.Day, q) || (q.Model != "" && row.Model != q.Model) {
				continue
			}
			result.Daily = append(result.Daily, row)
			total := result.Models[row.Model]
			if errTotal := total.merge(row.Totals); errTotal != nil {
				return errTotal
			}
			result.Models[row.Model] = total
			if errTotal := filtered.merge(row.Totals); errTotal != nil {
				return errTotal
			}
		}
		if q.From != "" || q.To != "" || q.Model != "" {
			result.Account.Totals = filtered
		}
		return nil
	})
	return result, errView
}

func (s *Store) Events(accountID string, q Query) ([]Event, int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	items := make([]Event, 0)
	if s.db == nil {
		return items, 0, fmt.Errorf("usage ledger unavailable")
	}
	total := 0
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	errView := s.db.View(func(tx *bbolt.Tx) error {
		if tx.Bucket([]byte("accounts")).Get([]byte(accountID)) == nil {
			return ErrAccountNotFound
		}
		prefix := accountID + "\x00"
		cursor := tx.Bucket([]byte("account-events")).Cursor()
		key, id := cursor.Seek([]byte(accountID + "\x01"))
		if key == nil {
			key, id = cursor.Last()
		} else {
			key, id = cursor.Prev()
		}
		for ; key != nil && strings.HasPrefix(string(key), prefix); key, id = cursor.Prev() {
			var event Event
			if errDecode := decode(tx.Bucket([]byte("events")).Get(id), &event); errDecode != nil {
				return errDecode
			}
			day := event.RequestedAt.Format("2006-01-02")
			if !dayMatches(day, q) || (q.Model != "" && q.Model != event.PricingModel) {
				continue
			}
			if total >= q.Offset && len(items) < limit {
				items = append(items, event)
			}
			total++
		}
		return nil
	})
	return items, total, errView
}

func rollupPageBounds(length int, q Query) (int, int) {
	start := max(0, min(q.Offset, length))
	limit := q.Limit
	if limit <= 0 {
		limit = 200
	}
	limit = min(limit, 1000)
	return start, min(start+limit, length)
}

// Rollups returns batched daily or hourly usage totals across all accounts.
// When a non-UTC timezone or hourly granularity is requested, retained events
// are bucketed in that timezone to avoid UTC day-boundary drift.
func (s *Store) Rollups(q Query) ([]RollupRow, int, string, error) {
	granularity := strings.ToLower(strings.TrimSpace(q.Granularity))
	if granularity == "" {
		granularity = "day"
	}
	if granularity != "day" && granularity != "hour" {
		return nil, 0, "", fmt.Errorf("granularity must be day or hour")
	}

	tzName := strings.TrimSpace(q.TZ)
	loc := time.UTC
	isUTC := true
	if tzName != "" && !strings.EqualFold(tzName, "UTC") {
		loaded, errLoc := time.LoadLocation(tzName)
		if errLoc != nil {
			return nil, 0, "", fmt.Errorf("invalid timezone %q", tzName)
		}
		loc = loaded
		isUTC = false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return make([]RollupRow, 0), 0, "", fmt.Errorf("usage ledger unavailable")
	}

	retentionDays := s.cfg.DetailRetentionDays
	if retentionDays <= 0 {
		retentionDays = 30
	}
	cutoff := s.nowFunc().UTC().AddDate(0, 0, -retentionDays)
	useDailyBefore := ""
	if granularity == "day" && !isUTC && !s.started.After(cutoff) {
		useDailyBefore = cutoff.Add(24 * time.Hour).In(loc).Format("2006-01-02")
	}
	defaultCurrency := s.current.EffectiveCurrency()

	type rollupKey struct {
		accountID    string
		day          string
		hour         int
		hasHour      bool
		model        string
		channelGroup string
		poolID       string
		tzMode       string
	}
	rowsByKey := make(map[rollupKey]*RollupRow)
	usedEvents := false
	usedDaily := false

	errView := s.db.View(func(tx *bbolt.Tx) error {
		accountMap := make(map[string]Account)
		if errAcc := tx.Bucket([]byte("accounts")).ForEach(func(_, raw []byte) error {
			var acc Account
			if errDecode := decode(raw, &acc); errDecode != nil {
				return errDecode
			}
			accountMap[acc.ID] = acc
			return nil
		}); errAcc != nil {
			return errAcc
		}

		// Permanent UTC daily bucket path (for UTC daily queries or older pre-retention days).
		if granularity == "day" && (isUTC || useDailyBefore != "") {
			mode := "utc_daily"
			if !isUTC {
				mode = "utc_daily_fallback"
			}
			if errDaily := tx.Bucket([]byte("daily")).ForEach(func(_, raw []byte) error {
				var row DailyTotal
				if errDecode := decode(raw, &row); errDecode != nil {
					return errDecode
				}
				if !isUTC && row.Day >= useDailyBefore {
					return nil
				}
				if !dayMatches(row.Day, q) || (q.Model != "" && q.Model != row.Model) {
					return nil
				}
				acc := accountMap[row.AccountID]
				if q.Provider != "" && !strings.EqualFold(acc.Provider, q.Provider) {
					return nil
				}
				currency := strings.TrimSpace(acc.Currency)
				if currency == "" {
					currency = defaultCurrency
				}
				k := rollupKey{
					accountID: row.AccountID,
					day:       row.Day,
					model:     row.Model,
					tzMode:    mode,
				}
				dst, ok := rowsByKey[k]
				if !ok {
					dst = &RollupRow{
						AccountID: row.AccountID,
						Provider:  acc.Provider,
						Label:     acc.Label,
						Day:       row.Day,
						Model:     row.Model,
						Currency:  currency,
						TZMode:    mode,
						Totals:    Totals{OutputUSD: "0", TotalUSD: "0"},
					}
					rowsByKey[k] = dst
				}
				if errMerge := dst.Totals.merge(row.Totals); errMerge != nil {
					return errMerge
				}
				usedDaily = true
				return nil
			}); errDaily != nil {
				return errDaily
			}
		}

		// Retained events path (for hourly queries and timezone-aligned daily queries).
		if granularity == "hour" || !isUTC {
			pending := tx.Bucket([]byte("pending"))
			if errEvents := tx.Bucket([]byte("events")).ForEach(func(key, raw []byte) error {
				if pending.Get(key) != nil {
					return nil
				}
				var event Event
				if errDecode := decode(raw, &event); errDecode != nil {
					return errDecode
				}
				acc := accountMap[event.AccountID]
				provider := strings.TrimSpace(event.Provider)
				if provider == "" {
					provider = acc.Provider
				}
				if q.Provider != "" && !strings.EqualFold(provider, q.Provider) {
					return nil
				}
				model := strings.TrimSpace(event.PricingModel)
				if q.Model != "" && q.Model != model {
					return nil
				}
				localTime := event.RequestedAt.In(loc)
				day := localTime.Format("2006-01-02")
				if granularity == "day" && useDailyBefore != "" && day < useDailyBefore {
					return nil
				}
				if !dayMatches(day, q) {
					return nil
				}
				currency := strings.TrimSpace(event.Valuation.Currency)
				if currency == "" {
					currency = strings.TrimSpace(acc.Currency)
				}
				if currency == "" {
					currency = defaultCurrency
				}
				k := rollupKey{
					accountID:    event.AccountID,
					day:          day,
					model:        model,
					channelGroup: strings.TrimSpace(event.Valuation.ChannelGroup),
					poolID:       strings.TrimSpace(event.PoolID),
					tzMode:       "events_tz",
				}
				var hourPtr *int
				if granularity == "hour" {
					h := localTime.Hour()
					k.hour = h
					k.hasHour = true
					hourPtr = &h
				}
				dst, ok := rowsByKey[k]
				if !ok {
					dst = &RollupRow{
						AccountID:    event.AccountID,
						Provider:     provider,
						Label:        acc.Label,
						PoolID:       k.poolID,
						ChannelGroup: k.channelGroup,
						Day:          day,
						Hour:         hourPtr,
						Model:        model,
						Currency:     currency,
						TZMode:       "events_tz",
						Totals:       Totals{OutputUSD: "0", TotalUSD: "0"},
					}
					rowsByKey[k] = dst
				}
				if errAdd := dst.Totals.addEvent(event); errAdd != nil {
					return errAdd
				}
				usedEvents = true
				return nil
			}); errEvents != nil {
				return errEvents
			}
		}
		return nil
	})
	if errView != nil {
		return nil, 0, "", errView
	}

	items := make([]RollupRow, 0, len(rowsByKey))
	for _, row := range rowsByKey {
		items = append(items, *row)
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Day != b.Day {
			return a.Day < b.Day
		}
		aHour, bHour := -1, -1
		if a.Hour != nil {
			aHour = *a.Hour
		}
		if b.Hour != nil {
			bHour = *b.Hour
		}
		if aHour != bHour {
			return aHour < bHour
		}
		if a.AccountID != b.AccountID {
			return a.AccountID < b.AccountID
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		if a.ChannelGroup != b.ChannelGroup {
			return a.ChannelGroup < b.ChannelGroup
		}
		return a.PoolID < b.PoolID
	})

	tzMode := "utc_daily"
	if granularity == "hour" {
		tzMode = "events_tz"
	} else if !isUTC {
		switch {
		case usedEvents && usedDaily:
			tzMode = "hybrid"
		case usedDaily:
			tzMode = "utc_daily_fallback"
		default:
			tzMode = "events_tz"
		}
	}

	total := len(items)
	start, end := rollupPageBounds(total, q)
	return items[start:end], total, tzMode, nil
}
