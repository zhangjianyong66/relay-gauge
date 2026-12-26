package dbtraffic

import (
	"context"
	"database/sql/driver"
	"net"
	"strings"
	"syscall"

	"github.com/go-sql-driver/mysql"
)

type connector struct {
	driver.Connector
	meter *Meter
	pool  string
}

type socketKey struct{}

type socket struct {
	net.Conn
	lifetime                    context.Context
	stop                        func() bool
	meter                       *Meter
	pool                        string
	label                       Label
	batchRows                   int64
	written, pending, isolation bool
}

// lifetime belongs to the whole node, not the request opening a connection.
// Rejection must also interrupt in-flight and already borrowed sessions.
func (meter *Meter) Connector(lifetime context.Context, config *mysql.Config, ranking bool) (driver.Connector, error) {
	pool := "main"
	if ranking {
		pool = "ranking"
	}
	config.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		wire := ctx.Value(socketKey{}).(*socket)
		conn, err := new(net.Dialer).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		wire.Conn = conn
		wire.lifetime = lifetime
		wire.stop = context.AfterFunc(lifetime, func() { _ = conn.Close() })
		return wire, nil
	}
	base, err := mysql.NewConnector(config)
	if err != nil {
		return nil, err
	}
	return &connector{base, meter, pool}, nil
}

func (source *connector) Connect(ctx context.Context) (driver.Conn, error) {
	wire := &socket{meter: source.meter, pool: source.pool}
	wire.start(Label{Business: "connection", Kind: "connect"})
	wire.meter.record(wire.label, Counts{Connect: 1})
	base, err := source.Connector.Connect(context.WithValue(ctx, socketKey{}, wire))
	if err != nil {
		return nil, err
	}
	conn := &connection{base.(MySQLConn), wire}
	if _, err := conn.ExecContext(ctx, "SET NAMES utf8mb4", nil); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (wire *socket) Close() error {
	wire.stop()
	return wire.Conn.Close()
}

func (wire *socket) SyscallConn() (syscall.RawConn, error) {
	return wire.Conn.(syscall.Conn).SyscallConn()
}

func (wire *socket) start(label Label) {
	label.Pool = wire.pool
	wire.label = label
	wire.batchRows = 0
	wire.written, wire.pending, wire.isolation = false, false, false
}

func (wire *socket) Write(data []byte) (int, error) {
	if err := wire.lifetime.Err(); err != nil {
		return 0, err
	}
	size, err := wire.Conn.Write(data)
	if size > 0 {
		delta := Counts{Sent: int64(size)}
		if wire.isolation && wire.written && !wire.pending {
			wire.start(Label{Business: "transaction", Kind: "control"})
		}
		if !wire.written {
			switch wire.label.Kind {
			case "prepare":
				delta.Prepare++
			case "close":
				delta.Close++
				if wire.label.Business == "connection" {
					delta.Quit++
				}
			case "ping":
				delta.Ping++
			case "connect":
			default:
				delta.SQL++
				delta.BatchRows = wire.batchRows
			}
		}
		wire.written, wire.pending = true, true
		wire.meter.record(wire.label, delta)
	}
	return size, err
}

func (wire *socket) Read(data []byte) (int, error) {
	size, err := wire.Conn.Read(data)
	if size > 0 {
		delta := Counts{Received: int64(size)}
		if wire.pending {
			delta.Turns++
			wire.pending = false
		}
		wire.meter.record(wire.label, delta)
	}
	return size, err
}

func (wire *socket) finish(result driver.Result, err error) {
	if !wire.written {
		return
	}
	if err != nil {
		wire.meter.record(wire.label, Counts{Failed: 1})
	} else if result != nil {
		if rows, err := result.RowsAffected(); err == nil && rows > 0 {
			wire.meter.record(wire.label, Counts{Affected: rows})
		}
	}
}

type MySQLConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.NamedValueChecker
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

type connection struct {
	MySQLConn
	wire *socket
}

func batchRows(query string) int64 {
	query = strings.TrimSpace(query)
	if len(query) < 6 || !strings.EqualFold(query[:6], "insert") {
		return 0
	}
	_, tuples, ok := strings.Cut(strings.ToLower(query), " values ")
	if !ok {
		return 0
	}
	tuples, _, _ = strings.Cut(tuples, "on duplicate")
	separators := strings.Count(tuples, "),(") + strings.Count(tuples, "), (")
	if separators == 0 {
		return 0
	}
	return int64(separators + 1)
}

func (conn *connection) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	conn.wire.start(classify(ctx, query))
	conn.wire.batchRows = batchRows(query)
	result, err := conn.MySQLConn.ExecContext(ctx, query, args)
	conn.wire.finish(result, err)
	return result, err
}

func (conn *connection) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	conn.wire.start(classify(ctx, query))
	rows, err := conn.MySQLConn.QueryContext(ctx, query, args)
	conn.wire.finish(nil, err)
	return rows, err
}

func (conn *connection) Ping(ctx context.Context) error {
	conn.wire.start(Label{Business: "connection", Kind: "ping"})
	return conn.MySQLConn.Ping(ctx)
}

func (conn *connection) Close() error {
	conn.wire.start(Label{Business: "connection", Kind: "close"})
	return conn.MySQLConn.Close()
}

func (conn *connection) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	conn.wire.start(Label{Business: "transaction", Kind: "control"})
	if opts.Isolation != 0 {
		conn.wire.label.Business = "session"
		conn.wire.isolation = true
	}
	tx, err := conn.MySQLConn.BeginTx(ctx, opts)
	conn.wire.finish(nil, err)
	if err != nil {
		return nil, err
	}
	return &transaction{tx, conn.wire}, nil
}

type transaction struct {
	driver.Tx
	wire *socket
}

func (tx *transaction) end(action func() error) error {
	tx.wire.start(Label{Business: "transaction", Kind: "control"})
	err := action()
	tx.wire.finish(nil, err)
	return err
}

func (tx *transaction) Commit() error   { return tx.end(tx.Tx.Commit) }
func (tx *transaction) Rollback() error { return tx.end(tx.Tx.Rollback) }

type mysqlStmt interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
	driver.NamedValueChecker
	driver.ColumnConverter
}

type statement struct {
	mysqlStmt
	wire      *socket
	label     Label
	batchRows int64
}

func (conn *connection) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	label := classify(ctx, query)
	conn.wire.start(Label{Business: label.Business, Kind: "prepare"})
	stmt, err := conn.MySQLConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &statement{stmt.(mysqlStmt), conn.wire, label, batchRows(query)}, nil
}

func (stmt *statement) Close() error {
	stmt.wire.start(Label{Business: stmt.label.Business, Kind: "close"})
	return stmt.mysqlStmt.Close()
}

func (stmt *statement) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	stmt.wire.start(stmt.label)
	stmt.wire.batchRows = stmt.batchRows
	result, err := stmt.mysqlStmt.ExecContext(ctx, args)
	stmt.wire.finish(result, err)
	return result, err
}

func (stmt *statement) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	stmt.wire.start(stmt.label)
	rows, err := stmt.mysqlStmt.QueryContext(ctx, args)
	stmt.wire.finish(nil, err)
	return rows, err
}
