package modelcheck

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"modelcheck/internal/relayprotocol"
)

// The durable request marker survives both token rotation and removal. Only
// jobs newly reserved in this transaction may be put back on the queue.
func enqueueAccessRechecks(ctx context.Context, tx *sql.Tx, id int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO relay_newapi_rechecks(request_id,connection_id)
 SELECT b.request_id,c.id FROM codex_relay_billing b
 JOIN codex_relay_requests r ON r.id=b.request_id
 JOIN codex_relay_request_costs costs ON costs.request_id=b.request_id
 JOIN codex_relay_billing_metadata m ON m.request_id=b.request_id
 JOIN codex_relay_request_upstreams u ON u.request_id=b.request_id
 JOIN relay_connections c ON c.id=m.connection_id
 JOIN relay_group_bindings g ON g.connection_id=c.id AND BINARY g.remote_id=BINARY costs.remote_group_id
 AND BINARY g.remote_key_id=BINARY m.remote_key_id AND g.unavailable=0
 JOIN station_groups sg ON sg.id=g.group_id AND sg.station_id=c.station_id AND sg.active=1
 LEFT JOIN relay_newapi_rechecks done ON done.request_id=b.request_id
 WHERE c.id=? AND c.station_id=m.station_id AND done.request_id IS NULL
 AND b.status IN ('expired','unavailable','pending','retrying') AND b.lease_owner IS NULL
 AND b.amount IS NULL AND b.raw_amount IS NULL AND COALESCE(b.reason,'')<>?
 AND r.finished_at BETWEEN UTC_TIMESTAMP(6)-INTERVAL 7 DAY AND UTC_TIMESTAMP(6)-INTERVAL 601 SECOND
 AND LOWER(m.account_id_hash)=LOWER(HEX(c.identity_hash)) AND m.provider=c.provider
 AND costs.connection_id=c.id AND BINARY costs.provider=BINARY c.provider AND BINARY costs.remote_key_id=BINARY m.remote_key_id
 AND LOWER(costs.account_id_hash)=LOWER(m.account_id_hash)
 AND BINARY costs.panel_origin=BINARY c.panel_url AND BINARY costs.gateway_base_url=BINARY c.base_url
 AND m.billing_source='X-Oneapi-Request-Id' AND m.remote_key_id<>'' AND m.billing_request_id<>''
 AND u.id_source=m.billing_source AND u.id_status='protocol' AND u.forwarding='forwarded'
 AND BINARY u.upstream_id=BINARY m.billing_request_id`, id, codexBillingOneTimeKeyRecheckReason)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE codex_relay_billing b JOIN relay_newapi_rechecks d ON d.request_id=b.request_id
 SET b.status='pending',b.reason=?,b.attempt=0,b.next_at=UTC_TIMESTAMP(6),b.lease_version=b.lease_version+1,d.queued=1
 WHERE d.connection_id=? AND d.queued=0 AND b.status NOT IN ('matched','conflict') AND b.lease_owner IS NULL`, codexBillingOneTimeKeyRecheckReason, id)
	return err
}

func (s *store) accessBilling(ctx context.Context, c relayConnection, q relayprotocol.BillingQuerier, query relayprotocol.BillingQuery) (record relayprotocol.BillingRecord, handled bool, err error) {
	session, issue, err := s.personalSession(ctx, c)
	if err != nil || session == nil || issue != "" {
		return record, false, err
	}
	record, err = q.QueryBilling(s.pacePersonal(ctx, c.PanelURL), session, "", query)
	var cooldown *accessCooldown
	if errors.As(err, &cooldown) {
		record = relayprotocol.BillingRecord{Status: "retryable", Reason: "rate_limited", RetryAfter: time.Until(time.UnixMilli(cooldown.until))}
	} else if err != nil {
		return record, true, err
	}
	if record.Reason == "not_found" {
		record.Status = "not_found"
	}
	fallback := record.Reason == "authorization_insufficient" || record.Reason == "authorization_expired"
	if fallback {
		issue = "用量 · 查看"
	}
	after := time.Now().Add(500 * time.Millisecond).UnixMilli()
	if record.Reason == "rate_limited" {
		if cooldown != nil {
			after = cooldown.until
		} else {
			after, err = s.browserQuota(ctx, c.PanelURL, "limited_other", time.Now().Add(record.RetryAfter).UnixMilli())
			if err != nil {
				return record, true, err
			}
			record.RetryAfter = time.Until(time.UnixMilli(after))
		}
	}
	err = s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE relay_newapi_access SET issue=?,billing=?,billing_after=? WHERE connection_id=?", issue, record.Status, after, c.ID)
		return err
	})
	return record, !fallback, err
}
