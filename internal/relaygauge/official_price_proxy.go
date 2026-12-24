package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
)

const priceProxyDDL = `CREATE TABLE IF NOT EXISTS official_price_proxy_bindings (
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 proxy_node_id CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 CONSTRAINT price_proxy_node_fk FOREIGN KEY (proxy_node_id) REFERENCES proxy_nodes(id)
) ENGINE=InnoDB`

type priceProxyView struct {
	Node      string `json:"node"`
	NodeID    string `json:"node_id_short"`
	ID        string `json:"proxy_node_id"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
}

func (s *store) priceProxy(ctx context.Context, tx *sql.Tx) (priceProxyView, error) {
	v := priceProxyView{Node: s.node, NodeID: shortNodeID(s.nodeID)}
	err := tx.QueryRowContext(ctx, `SELECT b.proxy_node_id,n.name,n.available FROM official_price_proxy_bindings b
 JOIN proxy_nodes n ON n.id=b.proxy_node_id AND n.node_id=b.node_id WHERE b.node_id=?`, s.nodeID).Scan(&v.ID, &v.Name, &v.Available)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return v, err
}

// Save and optional manual claim commit together. No network I/O under the DB lock.
func (s *store) configurePrices(binding *string, manual bool) error {
	var check *priceCheck
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if binding != nil {
			if *binding == "" {
				if manual {
					return validationError("请先选择核查代理。")
				}
				_, err := tx.ExecContext(ctx, "DELETE FROM official_price_proxy_bindings WHERE node_id=?", s.nodeID)
				return err
			}
			var available bool
			err := tx.QueryRowContext(ctx, "SELECT available FROM proxy_nodes WHERE node_id=? AND id=? FOR UPDATE", s.nodeID, *binding).Scan(&available)
			if errors.Is(err, sql.ErrNoRows) || err == nil && !available {
				return validationError("代理节点不可用，请重新选择。")
			}
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO official_price_proxy_bindings(node_id,proxy_node_id) VALUES(?,?)
 ON DUPLICATE KEY UPDATE proxy_node_id=VALUES(proxy_node_id)`, s.nodeID, *binding); err != nil {
				return err
			}
		}
		if !manual {
			return nil
		}
		var err error
		check, err = s.claimPriceCheck(ctx, tx, true)
		return err
	})
	if err != nil {
		return err
	}
	if check != nil {
		s.group.Go(func() {
			if err := s.runPriceCheck(check); err != nil {
				slog.Error("official_price.task_failed", "error", err)
			}
			s.wakePrices()
		})
	} else {
		s.wakePrices()
	}
	return nil
}

func (s *store) wakePrices() {
	select {
	case s.priceWake <- struct{}{}:
	default:
	}
}

type priceCheck struct {
	owner     string
	transport http.RoundTripper
}

// A manual check reserves the shared lease here, never via a shared queue.
func (s *store) claimPriceCheck(ctx context.Context, tx *sql.Tx, manual bool) (*priceCheck, error) {
	v, err := s.priceProxy(ctx, tx)
	if err != nil {
		return nil, err
	}
	if !v.Available {
		if manual {
			return nil, validationError("请先为当前服务配置可用的核查代理。")
		}
		return nil, nil
	}
	check := &priceCheck{owner: rand.Text()}
	res, err := tx.ExecContext(ctx, `UPDATE official_price_sync_runs SET owner=?,started=UTC_TIMESTAMP(6),
 lease_until=UTC_TIMESTAMP(6)+INTERVAL 60 SECOND,manual=0,attempt=IF(?,0,attempt)
 WHERE id=1 AND (lease_until IS NULL OR lease_until<=UTC_TIMESTAMP(6))
 AND (? OR (next_at<=UTC_TIMESTAMP(6) AND (attempt=0 OR node<>? OR next_at<=UTC_TIMESTAMP(6)-INTERVAL 30 SECOND)))`, check.owner, manual, manual, s.nodeID)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		if manual {
			return nil, validationError("已有核查正在进行，请稍后重试。")
		}
		return nil, nil
	}
	node, err := s.loadProxyNodeByID(ctx, tx, v.ID)
	if err == nil && node != nil {
		check.transport, err = stationNodeTransportSnapshot(node, false)
	}
	if err != nil || check.transport == nil {
		if manual {
			return nil, validationError("无法加载核查代理，请检查节点配置。")
		}
		// A failed proxy snapshot must follow normal retry scheduling.
		check.transport = nil
	}
	return check, nil
}

func (s *store) runPriceCheck(check *priceCheck) error {
	rates, err := fetchPrices(s.ctx, check.transport)
	return s.finishPriceCheck(check.owner, rates, err)
}
