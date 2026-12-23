package modelcheck

import (
	"context"
	"database/sql"
	"strconv"
	"time"
)

func (s *relayService) lockRelayStation(ctx context.Context, id int64, wait bool) (*storeNamedLock, error) {
	return s.db.namedLock(ctx, "relay-station", strconv.FormatInt(id, 10), wait)
}

type relayStationLockContextKey struct{}

func (lock *storeNamedLock) stationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return lock.context(context.WithValue(ctx, relayStationLockContextKey{}, lock))
}

func (s *store) relayStationTransaction(ctx context.Context, action func(context.Context, *sql.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lock, _ := ctx.Value(relayStationLockContextKey{}).(*storeNamedLock)
	if lock == nil {
		return s.transaction(action)
	}
	lock.writes.Lock()
	defer lock.writes.Unlock()
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	if err := lock.checkSession(ctx); err != nil {
		return err
	}
	// MySQL rolls this transaction back if the session holding the station lock dies.
	return inTransaction(ctx, lock.conn, action)
}

type browserStationKey struct {
	jobID        string
	owner        string
	connectionID int64
}

func batchBrowserStationKey(jobID, owner string, connectionID int64) browserStationKey {
	return browserStationKey{jobID: jobID, owner: owner, connectionID: connectionID}
}

type browserStationLease struct {
	lock    *storeNamedLock
	session string
	timer   *time.Timer
	version uint64
	expires time.Time
	inUse   int
	ending  bool
}

var browserStationExpired = validationError("此站点的同步已暂停，请重新读取官网分组和专用 Key。")

// A station lease spans the browser's listing, Key creation, and final save.
// The timer releases it after a disconnected page stops sending heartbeats.
func (s *relayService) renewBrowserStation(key browserStationKey, session string, existingOnly ...bool) (bool, error) {
	s.browserStationMu.Lock()
	defer s.browserStationMu.Unlock()

	lease := s.browserStations[key]
	if lease == nil {
		if len(existingOnly) > 0 && existingOnly[0] {
			return false, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		lock, err := s.lockRelayStation(ctx, key.connectionID, false)
		if lock == nil || err != nil {
			return false, err
		}
		lease = &browserStationLease{lock: lock, session: session}
		if s.browserStations == nil {
			s.browserStations = make(map[browserStationKey]*browserStationLease)
		}
		s.browserStations[key] = lease
	} else {
		if lease.session != session || lease.ending || !time.Now().Before(lease.expires) {
			return false, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := lease.lock.checkOwner(ctx); err != nil {
			s.endBrowserStationLocked(key, lease)
			return false, err
		}
	}
	if lease.timer != nil {
		lease.timer.Stop()
	}
	lease.version++
	version := lease.version
	duration := relaySyncBrowserLease
	if key.jobID == "quote" {
		duration = quoteLease
	}
	lease.expires = time.Now().Add(duration)
	lease.timer = time.AfterFunc(duration, func() {
		s.browserStationMu.Lock()
		defer s.browserStationMu.Unlock()
		if s.browserStations[key] == lease && lease.version == version {
			s.endBrowserStationLocked(key, lease)
		}
	})
	return true, nil
}

func (s *relayService) endBrowserStationLocked(key browserStationKey, lease *browserStationLease) {
	lease.ending = true
	lease.timer.Stop()
	if lease.inUse == 0 {
		delete(s.browserStations, key)
		lease.lock.release()
	}
}

func (s *relayService) releaseBrowserStation(key browserStationKey, session string) {
	s.browserStationMu.Lock()
	defer s.browserStationMu.Unlock()
	if lease := s.browserStations[key]; lease != nil && lease.session == session {
		s.endBrowserStationLocked(key, lease)
	}
}

func (s *relayService) useBrowserStation(ctx context.Context, key browserStationKey, session string) (context.Context, func(), error) {
	s.browserStationMu.Lock()
	lease := s.browserStations[key]
	if lease == nil || lease.session != session || lease.ending || !time.Now().Before(lease.expires) {
		s.browserStationMu.Unlock()
		return ctx, nil, browserStationExpired
	}
	lease.inUse++
	s.browserStationMu.Unlock()
	ctx, cancel := lease.lock.stationContext(ctx)
	release := func() {
		cancel()
		s.browserStationMu.Lock()
		defer s.browserStationMu.Unlock()
		lease.inUse--
		if lease.ending {
			s.endBrowserStationLocked(key, lease)
		}
	}
	if err := lease.lock.checkOwner(ctx); err != nil {
		release()
		return ctx, nil, err
	}
	return ctx, release, nil
}

type browserStationRequest struct {
	Results      []relaySyncResult `json:"results,omitempty"`
	ConnectionID int64             `json:"connection_id"`
	Owner        string            `json:"owner"`
	Action       string            `json:"action"`
}

func (s *relayService) browserStation(input browserStationRequest, session string) (map[string]bool, error) {
	if input.ConnectionID <= 0 || !validRelaySyncOwner(input.Owner) {
		return nil, validationError("浏览器同步页面标识或连接无效。")
	}
	key := browserStationKey{owner: input.Owner, connectionID: input.ConnectionID}
	switch input.Action {
	case "start":
		connection, err := s.db.loadRelayConnection(input.ConnectionID)
		if err != nil {
			return nil, err
		}
		if _, ok := relaySyncBrowserTaskForConnection(connection); !ok {
			return nil, validationError("请从已保存的浏览器站点发起同步。")
		}
		ready, err := s.renewBrowserStation(key, session)
		return map[string]bool{"ready": ready}, err
	case "heartbeat":
		ready, err := s.renewBrowserStation(key, session, true)
		return map[string]bool{"ready": ready}, err
	case "finish":
		defer s.releaseBrowserStation(key, session)
		if input.Results != nil {
			if err := s.finishManualStation(key, session, input.Results); err != nil {
				return nil, err
			}
		}
		return map[string]bool{"ready": false}, nil
	default:
		return nil, validationError("浏览器同步操作无效。")
	}
}

func (s *relayService) finishManualStation(key browserStationKey, session string, results []relaySyncResult) error {
	if len(results) == 0 || len(results) > 2000 {
		return validationError("站点同步结果无效。")
	}
	for _, r := range results {
		if !validBrowserSyncResult(r) || r.Kind == "channel" || r.Status == "channel_pending" {
			return validationError("站点同步结果无效。")
		}
	}
	ctx, release, err := s.useBrowserStation(context.Background(), key, session)
	if err != nil {
		return err
	}
	defer release()
	return s.db.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var micros int64
		connection, err := scanRelayConnection(tx.QueryRowContext(ctx, `SELECT `+relayConnectionFields+`,
   CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(6))*1000000 AS SIGNED) FROM relay_connections WHERE id=?`, key.connectionID), &micros)
		if err != nil {
			return err
		}
		task, ok := relaySyncBrowserTaskForConnection(connection)
		if !ok {
			return relayConnectionChanged
		}
		normalizeBrowserResults(task, results)
		return saveStationSyncStatus(ctx, tx, connection.StationID, relayStationSyncStatus{Source: "manual", UpdatedAt: time.UnixMicro(micros).UTC(), Results: results})
	})
}
