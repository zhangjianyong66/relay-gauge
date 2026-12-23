package modelcheck

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"sync"
	"time"
)

type storeNamedLock struct {
	db           *sql.DB
	conn         *sql.Conn
	connectionID uint64
	name         string
	instanceName string
	done         chan struct{}
	once         sync.Once
	writes       sync.Mutex
}

// Each lock uses a dedicated MySQL session. Blocking here leaves the work
// connection free, and locks for other operations on this process are distinct.
func (s *store) namedLock(ctx context.Context, scope, key string, wait bool) (*storeNamedLock, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var database string
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database); err != nil {
		discardConnection(conn)
		return nil, err
	}
	digest := sha256.Sum256([]byte(database + "\x00" + scope + "\x00" + key))
	name := fmt.Sprintf("modelcheck:%x", digest[:24])
	timeout := 0
	if wait {
		timeout = 1
	}
	for {
		var acquired sql.NullInt64
		var connectionID uint64
		if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?), CONNECTION_ID()", name, timeout).Scan(&acquired, &connectionID); err != nil {
			discardConnection(conn)
			return nil, err
		}
		if !acquired.Valid {
			discardConnection(conn)
			return nil, errStoreUnavailable
		}
		if acquired.Int64 == 1 {
			lock := &storeNamedLock{
				db: s.db, conn: conn, connectionID: connectionID,
				name: name, instanceName: instanceLockPrefix + s.instanceID, done: make(chan struct{}),
			}
			if err := lock.checkSession(ctx); err != nil {
				lock.release()
				return nil, err
			}
			return lock, nil
		}
		if !wait {
			return nil, conn.Close()
		}
	}
}

// Only call on acquisition or under writes, before opening a transaction.
func (lock *storeNamedLock) checkSession(ctx context.Context) error {
	var owned bool
	err := lock.conn.QueryRowContext(ctx, `SELECT COALESCE(IS_USED_LOCK(?) = CONNECTION_ID(), 0)
		AND IS_USED_LOCK(?) IS NOT NULL`, lock.name, lock.instanceName).Scan(&owned)
	if err != nil || !owned {
		return errStoreUnavailable
	}
	return nil
}

// Heartbeats and concurrent requests must never issue SQL on the session
// running a station transaction. A replacement owner does not renew this lock.
func (lock *storeNamedLock) checkOwner(ctx context.Context) error {
	var owned bool
	err := lock.db.QueryRowContext(ctx, `SELECT COALESCE(IS_USED_LOCK(?) = ?, 0)
		AND IS_USED_LOCK(?) IS NOT NULL`, lock.name, lock.connectionID, lock.instanceName).Scan(&owned)
	if err != nil || !owned {
		return errStoreUnavailable
	}
	return nil
}

func (lock *storeNamedLock) context(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		defer cancel()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-lock.done:
				return
			case <-ticker.C:
				checkCtx, stop := context.WithTimeout(ctx, 2*time.Second)
				err := lock.checkOwner(checkCtx)
				stop()
				if err != nil {
					return
				}
			}
		}
	}()
	return ctx, cancel
}

func (lock *storeNamedLock) release() {
	lock.once.Do(func() {
		close(lock.done)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := releaseLock(ctx, lock.conn, lock.name); err != nil {
			discardConnection(lock.conn)
			return
		}
		_ = lock.conn.Close()
	})
}
