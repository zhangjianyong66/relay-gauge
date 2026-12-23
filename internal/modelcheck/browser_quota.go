package modelcheck

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"time"
)

const (
	yyapiSensitiveInterval = int64(120_000)
	yyapiSensitiveWindow   = int64(20 * time.Minute / time.Millisecond)
	yyapiSensitiveLimit    = 10
	otherSensitiveInterval = int64(5_000)
)

type browserQuotaState struct {
	NextReadAt      int64   `json:"next_read_at,omitempty"`
	NextSensitiveAt int64   `json:"next_sensitive_at,omitempty"`
	CooldownUntil   int64   `json:"cooldown_until,omitempty"`
	SensitiveTimes  []int64 `json:"sensitive_times,omitempty"`
	DelayLevel      int     `json:"delay_level,omitempty"`
	LimitedAt       int64   `json:"limited_at,omitempty"`
	CleanRounds     int     `json:"clean_rounds,omitempty"`
}

func browserQuotaOriginHash(origin string) ([32]byte, error) {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Path != "" && parsed.Path != "/" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return [32]byte{}, errors.New("invalid browser quota origin")
	}
	return sha256.Sum256([]byte("modelcheck-browser-quota\x00" + parsed.Scheme + "://" + parsed.Host)), nil
}

func (state *browserQuotaState) reserve(now int64, origin string) int64 {
	if deadline := state.CooldownUntil; deadline > now {
		return deadline
	}
	state.CooldownUntil = 0
	state.SensitiveTimes = slices.DeleteFunc(state.SensitiveTimes, func(at int64) bool {
		return at <= now-yyapiSensitiveWindow
	})
	if origin == "https://www.yyapi.cloud" && len(state.SensitiveTimes) >= yyapiSensitiveLimit {
		return state.SensitiveTimes[0] + yyapiSensitiveWindow
	}
	interval := otherSensitiveInterval
	if origin == "https://www.yyapi.cloud" {
		interval = yyapiSensitiveInterval
	}
	interval = min(interval<<min(state.DelayLevel, 4), int64(10*time.Minute/time.Millisecond))
	if state.NextSensitiveAt > now {
		return state.NextSensitiveAt
	}
	state.NextSensitiveAt = now + interval
	if origin == "https://www.yyapi.cloud" {
		state.SensitiveTimes = append(state.SensitiveTimes, now)
	}
	return 0
}

func advanceBrowserQuota(state browserQuotaState, origin, action string, until int64, now int64) (browserQuotaState, int64, error) {
	switch action {
	case "read", "models":
		if deadline := max(state.CooldownUntil, state.NextReadAt); deadline > now {
			return state, deadline, nil
		}
		interval := int64(500)
		if origin == "https://www.yyapi.cloud" {
			interval = 1000
			if action == "models" {
				interval = 2000
			}
		}
		state.NextReadAt = now + interval
		return state, 0, nil
	case "check":
		if state.CooldownUntil > now {
			return state, state.CooldownUntil, nil
		}
		state.CooldownUntil = 0
		return state, 0, nil
	case "create":
		return state, state.reserve(now, origin), nil
	case "reveal":
		return state, state.reserve(now, origin), nil
	case "limited_create", "limited_reveal", "limited_other":
		state.DelayLevel = min(state.DelayLevel+1, 4)
		state.LimitedAt = now
		state.CleanRounds = 0
		backoff := int64(30_000) << min(state.DelayLevel-1, 4)
		if origin == "https://www.yyapi.cloud" {
			backoff = yyapiSensitiveInterval << min(state.DelayLevel-1, 4)
		}
		backoff = min(backoff, int64(10*time.Minute/time.Millisecond))
		state.CooldownUntil = max(state.CooldownUntil, until, now+backoff)
		state.NextSensitiveAt = max(state.NextSensitiveAt, state.CooldownUntil)
		return state, state.CooldownUntil, nil
	case "success":
		if state.DelayLevel > 0 && state.LimitedAt > 0 && now-state.LimitedAt >= int64(24*time.Hour/time.Millisecond) {
			state.CleanRounds++
			if state.CleanRounds >= 3 {
				state.DelayLevel--
				state.CleanRounds = 0
			}
		}
		return state, 0, nil
	default:
		return state, 0, errors.New("invalid browser quota action")
	}
}

func (s *store) browserQuota(ctx context.Context, origin, action string, until int64) (int64, error) {
	hash, err := browserQuotaOriginHash(origin)
	if err != nil {
		return 0, err
	}
	now := time.Now().UnixMilli()
	var deadline int64
	err = s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO relay_browser_quota (origin_hash, state) VALUES (?, '{}')`, hash[:]); err != nil {
			return err
		}
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT state FROM relay_browser_quota WHERE origin_hash = ? FOR UPDATE`, hash[:]).Scan(&raw); err != nil {
			return err
		}
		state := browserQuotaState{}
		if err := json.Unmarshal(raw, &state); err != nil {
			return err
		}
		state, deadline, err = advanceBrowserQuota(state, origin, action, until, now)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(state)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE relay_browser_quota SET state = ? WHERE origin_hash = ?`, encoded, hash[:])
		return err
	})
	return deadline, err
}
