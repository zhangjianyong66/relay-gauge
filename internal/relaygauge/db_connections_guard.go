package relaygauge

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/dbtraffic"
)

// Shared by both pools of one node only. A new socket (including a tunnel
// reconnect) is not a continuation of a previously verified MySQL session.
type databaseGuard struct {
	ctx          context.Context
	stop         context.CancelCauseFunc
	target       databaseTarget
	cipher       cipher.AEAD
	ordinary     chan struct{}
	waitObserver func(string, time.Duration)
}

// The driver may include socket paths and server text in its diagnostics.
// Use a fixed event and suppress the close cascade when rejecting the node.
func (g *databaseGuard) Print(...any) {
	if g.ctx.Err() == nil {
		slog.Warn("database.driver_error", "event", "database.driver_error")
	}
}

type identityFailure struct{ error }

func (g *databaseGuard) reject(err error) error {
	if g == nil {
		return err
	}
	failure := identityFailure{err}
	g.stop(failure)
	return failure
}

type guardedConnector struct {
	driver.Connector
	guard   *databaseGuard
	slots   chan struct{}
	mu      sync.Mutex
	backoff time.Duration
	next    time.Time
}

type guardedConn struct {
	dbtraffic.MySQLConn
	guard *databaseGuard
}

func (c *guardedConn) ResetSession(ctx context.Context) error {
	if c.guard.ctx.Err() != nil {
		return driver.ErrBadConn
	}
	return c.MySQLConn.ResetSession(ctx)
}

var errReconnectLimited = errors.New("MySQL 重连冷却中")

func disconnected(err error) bool {
	var netErr *net.OpError
	return errors.Is(err, mysql.ErrInvalidConn) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &netErr) || errors.Is(err, errReconnectLimited)
}

// Limit simultaneous handshakes, not open sessions. Never hold a connection
// while sleeping through a network outage; a later borrower probes recovery.
func (c *guardedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := context.Cause(c.guard.ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	limited := time.Now().Before(c.next)
	c.mu.Unlock()
	if limited {
		return nil, errReconnectLimited
	}
	conn, err := c.connect(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.backoff = 0
		c.next = time.Time{}
	} else if cause := context.Cause(c.guard.ctx); cause != nil {
		return nil, cause
	} else if ctx.Err() != nil {
		return nil, ctx.Err()
	} else if disconnected(err) {
		if !time.Now().Before(c.next) {
			c.backoff = min(8*time.Second, max(250*time.Millisecond, 2*c.backoff))
			c.next = time.Now().Add(c.backoff)
			slog.Warn("database.reconnect_limited", "event", "database.reconnect_limited", "delay_ms", c.backoff.Milliseconds())
		}
		// Hide dial addresses and prevent database/sql retrying failed setup.
		err = mysql.ErrInvalidConn
	} else {
		err = errors.New("无法建立并核验 MySQL 连接。")
	}
	return conn, err
}

func (c *guardedConnector) connect(ctx context.Context) (driver.Conn, error) {
	if err := context.Cause(c.guard.ctx); err != nil {
		return nil, err
	}
	base, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	conn := &guardedConn{base.(dbtraffic.MySQLConn), c.guard}
	if err = c.guard.verify(ctx, conn); err == nil {
		err = context.Cause(c.guard.ctx)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// The driver owns the row buffers until Next/Close. Check inside that window
// and keep the original order: no access to application tables on a wrong host.
func (g *databaseGuard) verify(ctx context.Context, conn driver.QueryerContext) error {
	check := func(query string, n int, match func([][]byte) error) error {
		rows, err := conn.QueryContext(ctx, query, nil)
		if err != nil {
			if missingTable(err) {
				return g.reject(errIdentityMissing)
			}
			return err
		}
		defer rows.Close()
		values := make([]driver.Value, n)
		if err := rows.Next(values); err != nil {
			if errors.Is(err, io.EOF) {
				return g.reject(errIdentityMissing)
			}
			return err
		}
		fields := make([][]byte, n)
		for i, v := range values {
			b, ok := v.([]byte)
			if !ok {
				return g.reject(errIdentityMissing)
			}
			fields[i] = b
		}
		if err := match(fields); err != nil {
			return g.reject(err)
		}
		return rows.Close()
	}
	if err := check("SELECT @@server_uuid, DATABASE(), CURRENT_USER()", 3, func(v [][]byte) error {
		return g.target.matchConnection(string(v[0]), string(v[1]), string(v[2]))
	}); err != nil {
		return err
	}
	return check("SELECT database_id, key_check FROM relaygauge_database_identity WHERE id = 1", 2, func(v [][]byte) error {
		return (&store{cipher: g.cipher}).matchIdentity(g.target, string(v[0]), v[1])
	})
}
