package modelcheck

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type modelPrice struct {
	Model       string     `json:"model"`
	Active      *priceRate `json:"active"`
	Version     string     `json:"version"`
	Kind        string     `json:"kind"`
	ObservedAt  string     `json:"observed_at"`
	EnabledAt   string     `json:"enabled_at"`
	FirstAt     string     `json:"first_at"`
	CheckedAt   string     `json:"checked_at"`
	Candidate   *priceRate `json:"candidate"`
	CandidateID string     `json:"candidate_id"`
	Status      string     `json:"status"`
	Rejected    *priceRate `json:"rejected,omitempty"`
	Missing     int        `json:"missing"`
	Backfilled  int        `json:"backfilled"`
}
type priceChange struct {
	Model      string     `json:"model"`
	Price      *priceRate `json:"price"`
	Previous   *priceRate `json:"previous"`
	Event      string     `json:"event"`
	Version    string     `json:"version"`
	At         string     `json:"at"`
	Backfilled int        `json:"backfilled"`
}

func priceID() string { var b [12]byte; rand.Read(b[:]); return fmt.Sprintf("%x", b) }
func (p *modelPrice) activate(rate *priceRate, kind, id, at string) priceChange {
	change := priceChange{Model: p.Model, Previous: p.Active, Price: rate, Version: id, At: at, Event: kind}
	if p.Active == nil {
		p.FirstAt = at
	}
	p.Active, p.Version, p.Kind, p.EnabledAt, p.ObservedAt = rate, id, kind, at, p.CheckedAt
	p.Status, p.Candidate, p.CandidateID, p.Rejected = "active", nil, "", nil
	return change
}
func (p *modelPrice) observe(rate *priceRate, at string) (changes []priceChange) {
	p.CheckedAt = at
	if p.Active == nil {
		return []priceChange{p.activate(rate, "enabled", priceID(), at)}
	}
	// Old snapshots predate cache tracking. Populate absent metadata without changing billable rates.
	if p.Kind == "seed" && rate != nil && p.Active.Cached == "" && p.Active.LongCached == "" {
		enriched := *p.Active
		enriched.Cached, enriched.LongCached = rate.Cached, rate.LongCached
		if enriched == *rate {
			p.Active = rate
		}
	}
	if p.Candidate != nil {
		if rate != nil && *rate == *p.Candidate {
			return
		}
		changes = append(changes, priceChange{Model: p.Model, Price: p.Candidate, Previous: p.Active, Event: "superseded", Version: p.CandidateID, At: at})
		p.Candidate, p.CandidateID = nil, ""
	}
	switch {
	case rate == nil:
		p.Status = "absent"
	case *rate == *p.Active:
		p.Status = "active"
		p.Rejected = nil
	case p.Rejected != nil && *rate == *p.Rejected:
		p.Status = "rejected"
	default:
		p.Rejected = nil
		p.Status, p.Candidate, p.CandidateID = "pending", rate, priceID()
		changes = append(changes, priceChange{Model: p.Model, Price: rate, Previous: p.Active, Version: p.CandidateID, Event: "pending", At: at})
	}
	return
}
func (p *modelPrice) decide(id string, confirm bool, at string) (priceChange, error) {
	if id == "" || p.CandidateID != id || p.Candidate == nil {
		return priceChange{}, validationError("报价已变化或已处理，请刷新后再试。")
	}
	if confirm {
		return p.activate(p.Candidate, "confirmed", id, at), nil
	}
	p.Rejected, p.Status, p.Candidate, p.CandidateID = p.Candidate, "rejected", nil, ""
	return priceChange{Model: p.Model, Price: p.Rejected, Previous: p.Active, Version: id, Event: "rejected", At: at}, nil
}

func (s *store) initPrices(ctx context.Context) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS official_model_prices(model VARCHAR(191) PRIMARY KEY,data LONGTEXT NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
		`CREATE TABLE IF NOT EXISTS official_model_price_history(id BIGINT PRIMARY KEY AUTO_INCREMENT, model VARCHAR(191),data LONGTEXT NOT NULL, KEY(model,id)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
		`CREATE TABLE IF NOT EXISTS official_price_sync_runs(id BIGINT PRIMARY KEY AUTO_INCREMENT, started DATETIME(6), finished DATETIME(6),message TEXT, node VARCHAR(64), next_at DATETIME(6), last_success DATETIME(6),lease_until DATETIME(6),owner VARCHAR(64),attempt INT DEFAULT 0,fill BOOLEAN DEFAULT FALSE,manual BOOLEAN DEFAULT FALSE) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		priceBackfillDDL, priceProxyDDL, estimateDDL,
	} {
		if _, err := s.conn.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return inTransaction(ctx, s.conn, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT IGNORE INTO official_price_sync_runs(id,next_at,fill) VALUES(1,UTC_TIMESTAMP(6),1)`)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if n == 0 || err != nil {
			return err
		}
		prices := map[string]*modelPrice{}
		var changes []priceChange
		for model, rate := range seedPrices() {
			p := &modelPrice{Model: model, CheckedAt: officialPriceVersion + "T00:00:00Z"}
			changes = append(changes, p.activate(&rate, "seed", officialPriceVersion, p.CheckedAt))
			prices[model] = p
		}
		return savePrices(ctx, tx, prices, changes)
	})
}
func savePrices(ctx context.Context, tx *sql.Tx, prices map[string]*modelPrice, changes []priceChange) error {
	// Bulk statements keep bootstrap short even across the SSH database tunnel.
	for _, items := range []struct {
		table  string
		suffix string
	}{
		{"official_model_prices", " ON DUPLICATE KEY UPDATE data=VALUES(data)"},
		{"official_model_price_history", ""},
	} {
		var args []any
		add := func(model string, v any) error {
			data, e := json.Marshal(v)
			if e == nil {
				args = append(args, model, data)
			}
			return e
		}
		if items.suffix != "" {
			for model, p := range prices {
				if err := add(model, p); err != nil {
					return err
				}
			}
		} else {
			for _, c := range changes {
				if err := add(c.Model, c); err != nil {
					return err
				}
			}
		}
		if len(args) > 0 {
			if _, err := tx.ExecContext(ctx, "INSERT INTO "+items.table+"(model,data) VALUES "+strings.TrimSuffix(strings.Repeat("(?,?),", len(args)/2), ",")+items.suffix, args...); err != nil {
				return err
			}
		}
	}
	return nil
}
func readPrices(ctx context.Context, tx *sql.Tx) (map[string]*modelPrice, error) {
	rows, err := tx.QueryContext(ctx, "SELECT data FROM official_model_prices")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*modelPrice{}
	for rows.Next() {
		var data []byte
		var p modelPrice
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &p); err != nil {
			return nil, err
		}
		out[p.Model] = &p
	}
	return out, rows.Err()
}
func priceTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
