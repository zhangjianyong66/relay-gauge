package modelcheck

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"modelcheck/internal/relayprotocol"
	"modelcheck/internal/relaytransport"
	"modelcheck/internal/responses"
)

type codexBillingSnapshot struct {
	RequestID      string
	BillingID      string
	BillingSource  string
	StationID      int64
	ConnectionID   int64
	Provider       string
	AccountIDHash  string
	RemoteGroupID  string
	RemoteKeyID    string
	PanelOrigin    string
	GatewayBaseURL string
}

func (s *store) loadCodexBillingSnapshot(parent context.Context, requestID string) (codexBillingSnapshot, error) {
	var snapshot codexBillingSnapshot
	err := s.withCodexChannelRead(parent, func(ctx context.Context, tx *sql.Tx) error {
		var stationID, connectionID sql.NullInt64
		var provider, account, groupID, keyID, panel, gateway sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT b.request_id,
			COALESCE(CAST(metadata.billing_request_id AS CHAR), CAST(b.billing_id AS CHAR), ''),
			COALESCE(metadata.billing_source, b.billing_source, ''),
			COALESCE(metadata.station_id, b.station_id), COALESCE(metadata.connection_id, b.connection_id),
			COALESCE(metadata.provider, b.provider), COALESCE(metadata.account_id_hash, b.account_id_hash),
			c.remote_group_id, COALESCE(metadata.remote_key_id, b.remote_key_id),
			c.panel_origin, c.gateway_base_url
			FROM codex_relay_billing b
			LEFT JOIN codex_relay_billing_metadata metadata ON metadata.request_id = b.request_id
			LEFT JOIN codex_relay_request_costs c ON c.request_id = b.request_id
			WHERE b.request_id = ?`, requestID).Scan(&snapshot.RequestID, &snapshot.BillingID, &snapshot.BillingSource,
			&stationID, &connectionID, &provider, &account, &groupID, &keyID, &panel, &gateway)
		if err != nil {
			return err
		}
		if stationID.Valid {
			snapshot.StationID = stationID.Int64
		}
		if connectionID.Valid {
			snapshot.ConnectionID = connectionID.Int64
		}
		snapshot.Provider, snapshot.AccountIDHash = provider.String, account.String
		snapshot.RemoteGroupID, snapshot.RemoteKeyID = groupID.String, keyID.String
		snapshot.PanelOrigin, snapshot.GatewayBaseURL = panel.String, gateway.String
		return nil
	})
	return snapshot, err
}

func (s *relayService) runCodexBillingJob(ctx context.Context, job codexBillingJob) (relayprotocol.BillingRecord, error) {
	ctx, queryCancel := context.WithTimeout(ctx, 20*time.Second)
	defer queryCancel()
	snapshot, err := s.db.loadCodexBillingSnapshot(ctx, job.RequestID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return relayprotocol.BillingRecord{Status: "unavailable", Reason: "identity_missing"}, nil
		}
		return relayprotocol.BillingRecord{}, err
	}
	if snapshot.ConnectionID <= 0 || snapshot.BillingID == "" || snapshot.RemoteKeyID == "" {
		return relayprotocol.BillingRecord{Status: "unavailable", Reason: "identity_missing"}, nil
	}
	lock, err := s.lockRelayStation(ctx, snapshot.ConnectionID, true)
	if err != nil {
		return billingLocalFailure(err)
	}
	defer lock.release()
	ctx, cancel := lock.stationContext(ctx)
	defer cancel()
	connection, err := s.db.loadRelayConnection(snapshot.ConnectionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return relayprotocol.BillingRecord{Status: "unavailable", Reason: "identity_changed"}, nil
		}
		return relayprotocol.BillingRecord{}, err
	}
	if !billingConnectionMatches(snapshot, connection) {
		return relayprotocol.BillingRecord{Status: "unavailable", Reason: "identity_changed"}, nil
	}
	newAPIBrowserKey := isNewAPIBrowserKeyConnection(snapshot, connection)
	if isBrowserRelayConnection(connection) && !newAPIBrowserKey {
		return relayprotocol.BillingRecord{Status: "unavailable", Reason: "unsupported"}, nil
	}
	var session relayprotocol.Session
	var querySession *relayprotocol.Session
	var protocol relayprotocol.Protocol
	if newAPIBrowserKey {
		if snapshot.BillingSource != responses.NewAPIRequestIDHeader {
			return relayprotocol.BillingRecord{Status: "unavailable", Reason: "request_id_missing"}, nil
		}
		protocol, err = s.protocolFor("newapi", connection.PanelURL, snapshot.StationID)
	} else {
		if !connection.Connected {
			return relayprotocol.BillingRecord{Status: "unavailable", Reason: "authorization_expired"}, nil
		}
		if err := json.Unmarshal(connection.Session, &session); err != nil || session.AccountID != connection.AccountID {
			return relayprotocol.BillingRecord{Status: "unavailable", Reason: "authorization_expired"}, nil
		}
		protocol, err = s.protocol(connection)
	}
	if err != nil {
		return billingLocalFailure(err)
	}
	if newAPIBrowserKey {
		querySession = nil
	} else {
		protocol, err = relayprotocol.ForSession(protocol, &session)
		if err != nil {
			if errors.Is(err, relayprotocol.ErrUnsupported) {
				return relayprotocol.BillingRecord{Status: "unavailable", Reason: "unsupported"}, nil
			}
			return billingLocalFailure(err)
		}
		querySession = &session
	}
	querier, ok := protocol.(relayprotocol.BillingQuerier)
	if !ok {
		return relayprotocol.BillingRecord{Status: "unavailable", Reason: "unsupported"}, nil
	}
	query := relayprotocol.BillingQuery{RequestID: snapshot.BillingID, RemoteKeyID: snapshot.RemoteKeyID}
	var key string
	if newAPIBrowserKey {
		if result, handled, e := s.db.accessBilling(ctx, connection, querier, query); handled || e != nil {
			return result, e
		}
		key, err = s.db.lookupRelayKeySecret(snapshot.ConnectionID, snapshot.RemoteGroupID, snapshot.RemoteKeyID)
		if err != nil {
			return relayprotocol.BillingRecord{}, err
		}
		if key == "" {
			return relayprotocol.BillingRecord{Status: "unavailable", Reason: "authorization_insufficient"}, nil
		}
	} else if isNewAPIBillingProvider(snapshot.Provider) && !newAPIHasUserBillingSession(&session) {
		querySession = nil
		key, err = s.db.lookupRelayKeySecret(snapshot.ConnectionID, snapshot.RemoteGroupID, snapshot.RemoteKeyID)
		if err != nil {
			return relayprotocol.BillingRecord{}, err
		}
		if key == "" {
			return relayprotocol.BillingRecord{Status: "unavailable", Reason: "authorization_insufficient"}, nil
		}
	}
	refresh := func() error {
		if err := protocol.Refresh(ctx, &session); err != nil {
			return err
		}
		data, err := json.Marshal(session)
		if err != nil {
			return err
		}
		if err := s.db.updateRelaySession(ctx, connection.ID, connection.Revision, data); err != nil {
			return err
		}
		connection.Session = data
		return nil
	}
	if querySession != nil && !session.ExpiresAt.IsZero() && time.Until(session.ExpiresAt) < 15*time.Second {
		if err := refresh(); err != nil {
			if errors.Is(err, relayprotocol.ErrUnauthorized) {
				return relayprotocol.BillingRecord{Status: "unavailable", Reason: "authorization_expired"}, nil
			}
			return billingLocalFailure(err)
		}
	}
	queryOnce := func() (relayprotocol.BillingRecord, error) {
		result, queryErr := querier.QueryBilling(ctx, querySession, key, query)
		return result, queryErr
	}
	result, queryErr := queryOnce()
	if queryErr != nil {
		return relayprotocol.BillingRecord{}, queryErr
	}
	if querySession != nil && result.Status == "unavailable" && result.Reason == "authorization_expired" {
		if refreshErr := refresh(); refreshErr == nil {
			result, queryErr = queryOnce()
			if queryErr != nil {
				return relayprotocol.BillingRecord{}, queryErr
			}
		} else if !errors.Is(refreshErr, relayprotocol.ErrUnauthorized) {
			return relayprotocol.BillingRecord{}, refreshErr
		}
	}
	if querySession != nil && result.Status == "unavailable" && result.Reason == "authorization_expired" && isNewAPIBillingProvider(snapshot.Provider) {
		key, err = s.db.lookupRelayKeySecret(snapshot.ConnectionID, snapshot.RemoteGroupID, snapshot.RemoteKeyID)
		if err != nil {
			return relayprotocol.BillingRecord{}, err
		}
		if key != "" {
			result, queryErr = querier.QueryBilling(ctx, nil, key, query)
			if queryErr != nil {
				return relayprotocol.BillingRecord{}, queryErr
			}
		}
	}
	return result, nil
}

func billingConnectionMatches(snapshot codexBillingSnapshot, connection relayConnection) bool {
	if connection.ID != snapshot.ConnectionID || connection.StationID != snapshot.StationID ||
		!strings.EqualFold(connection.Provider, snapshot.Provider) ||
		relayOrigin(connection.PanelURL) != snapshot.PanelOrigin || connection.BaseURL != snapshot.GatewayBaseURL {
		return false
	}
	identity := relayIdentity(connection.Provider, connection.PanelURL, connection.AccountID)
	return hex.EncodeToString(identity[:]) == snapshot.AccountIDHash
}

func newAPIHasUserBillingSession(session *relayprotocol.Session) bool {
	if session == nil {
		return false
	}
	if session.AccessToken != "" {
		return true
	}
	return session.UserID != "" && len(session.Cookies) > 0
}

func isNewAPIBillingProvider(provider string) bool {
	switch provider {
	case "newapi", "new-api":
		return true
	}
	return false
}

func isNewAPIBrowserKeyConnection(snapshot codexBillingSnapshot, connection relayConnection) bool {
	return snapshot.Provider == browserNewAPIProvider && connection.Provider == browserNewAPIProvider &&
		connection.PanelURL != "" && connection.BaseURL != "" && isBrowserRelayConnection(connection)
}

func billingLocalFailure(err error) (relayprotocol.BillingRecord, error) {
	if errors.Is(err, relaytransport.ErrProxyNotConfigured) || errors.Is(err, relaytransport.ErrProxyUnavailable) || errors.Is(err, relaytransport.ErrProxyAddress) {
		return relayprotocol.BillingRecord{Status: "retryable", Reason: "proxy_failure"}, nil
	}
	if errors.Is(err, relayprotocol.ErrUnsupported) {
		return relayprotocol.BillingRecord{Status: "unavailable", Reason: "unsupported"}, nil
	}
	if errors.Is(err, relayprotocol.ErrUnauthorized) {
		return relayprotocol.BillingRecord{Status: "unavailable", Reason: "authorization_expired"}, nil
	}
	return relayprotocol.BillingRecord{}, err
}
