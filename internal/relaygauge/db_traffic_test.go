package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
)

type databaseTrafficWindow struct {
	Start         time.Time
	Seconds       float64
	Before, After serverTraffic
	Warmup, Work  trafficWork
	MainReady     [2]bool
	Nodes         [2]dbtraffic.Sample
	Checks        dbtraffic.Counts
}

func TestDBTrafficWindowMySQL(t *testing.T) {
	scenario := os.Getenv("RELAYGAUGE_TEST_TRAFFIC")
	if scenario == "" {
		t.Skip("use ./scripts/test.sh db-traffic")
	}
	warmup, duration := 2*time.Minute, 5*time.Minute
	if os.Getenv("RELAYGAUGE_TEST_TRAFFIC_SMOKE") == "1" {
		warmup, duration = 2*time.Second, 5*time.Second
	}
	meters := [2]*dbtraffic.Meter{{}, {}}
	observer := newTrafficObserver(t)
	work := newTrafficWorkload(t, meters)
	defer work.close()
	window := work.measureWindow(observer, meters, scenario, warmup, duration, nil)
	data, err := json.Marshal(window)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("DB_TRAFFIC %s", data)
}

func (work *trafficWorkload) measureWindow(observer trafficObserver, meters [2]*dbtraffic.Meter, scenario string, warmup, duration time.Duration, observe func() func()) databaseTrafficWindow {
	t := work.t
	var checkID uint64
	if err := work.check.QueryRowContext(t.Context(), "SELECT CONNECTION_ID()").Scan(&checkID); err != nil {
		t.Fatal(err)
	}
	var window databaseTrafficWindow
	window.Warmup = work.run(scenario, warmup)
	time.Sleep(50 * time.Millisecond)
	observer.waitForCheckIdle(t, checkID)
	work.checkMeter.Drain()
	window.Before = observer.snapshot(t)
	for index, meter := range meters {
		for _, row := range meter.Drain().Rows {
			if row.Pool == "main" && row.SQL > 0 && row.Sent > 0 && row.Received > 0 {
				window.MainReady[index] = true
			}
		}
	}
	if observe != nil {
		stop := observe()
		defer stop()
	}
	window.Start = time.Now()
	window.Work = work.run(scenario, duration)
	observer.waitForCheckIdle(t, checkID)
	window.Seconds = time.Since(window.Start).Seconds()
	for index, meter := range meters {
		window.Nodes[index] = meter.Drain()
	}
	window.Checks = work.checkMeter.Drain().Total
	window.After = observer.snapshot(t)
	return window
}

func TestDBTrafficDisconnectMySQL(t *testing.T) {
	database := newTestDatabase(t)
	database.SetMaxIdleConns(0)
	observer := newTrafficObserver(t)
	config := preflightTestTarget(t, database)
	config.meter = new(dbtraffic.Meter)
	pool, err := config.openPool(false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	pool.SetMaxIdleConns(0)
	before := observer.disconnectedSnapshot(t, config.User)
	var value int
	if err := pool.QueryRow("SELECT 1").Scan(&value); err != nil || value != 1 {
		t.Fatal("short-lived query failed")
	}
	counts := config.meter.Drain().Total
	after := observer.disconnectedSnapshot(t, config.User)
	if counts.Connect != 1 || counts.Quit != 1 {
		t.Fatalf("expected one short-lived connection: %+v", counts)
	}
	checkTrafficDelta(t, before, after, counts)
}

func checkTrafficDelta(t *testing.T, before, after serverTraffic, counts dbtraffic.Counts) {
	t.Helper()
	if after.Questions-before.Questions != counts.SQL+counts.Quit || after.Received-before.Received != counts.Sent ||
		after.Sent-before.Sent != counts.Received || after.Connections-before.Connections != counts.Connect {
		t.Fatalf("server mismatch: %+v before=%+v after=%+v", counts, before, after)
	}
}

func TestDBTrafficMySQL(t *testing.T) {
	for _, ranking := range []bool{false, true} {
		database := newTestDatabase(t)
		database.SetMaxIdleConns(0)
		config := preflightTestTarget(t, database)
		config.meter = new(dbtraffic.Meter)
		observer := newTrafficObserver(t)
		before := observer.disconnectedSnapshot(t, config.User)
		pool, err := config.openPool(ranking, ranking)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		pool.SetMaxOpenConns(1)
		if err := pool.Ping(); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec("CREATE TABLE traffic_fixture (id INT PRIMARY KEY)"); err != nil {
			t.Fatal(err)
		}
		transaction, err := pool.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := transaction.Exec("INSERT INTO traffic_fixture VALUES (?), (?)", 1, 2); err != nil {
			t.Fatal(err)
		}
		if err := transaction.Commit(); err != nil {
			t.Fatal(err)
		}
		rollback, err := pool.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := rollback.Rollback(); err != nil {
			t.Fatal(err)
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := pool.ExecContext(canceled, "SELECT 1"); !errors.Is(err, context.Canceled) {
			t.Fatal("local cancellation failed")
		}
		for range 2 {
			if _, err := pool.Exec("INSERT INTO traffic_fixture VALUES (1)"); err == nil {
				t.Fatal("duplicate insert succeeded")
			}
		}
		pool.SetMaxIdleConns(0)
		var value int
		if err := pool.QueryRow("SELECT 1").Scan(&value); err != nil || value != 1 {
			t.Fatal("reconnect failed")
		}
		counts := config.meter.Drain().Total
		after := observer.disconnectedSnapshot(t, config.User)
		checkTrafficDelta(t, before, after, counts)
		prepared := int64(1)
		if ranking {
			prepared = 0
		}
		if counts.SQL != 12 || counts.Failed != 2 || counts.Affected != 2 || counts.BatchRows != 2 || counts.Prepare != prepared ||
			counts.Close != 2+prepared || counts.Quit != 2 || counts.Ping != 1 || counts.Connect != 2 || counts.Turns != 15+prepared ||
			counts.Sent == 0 || counts.Received == 0 {
			t.Fatalf("ranking=%t: %+v", ranking, counts)
		}
	}
}

func TestDBTrafficLogMySQL(t *testing.T) {
	config := preflightTestTarget(t, newTestDatabase(t))
	config.meter = new(dbtraffic.Meter)
	var output bytes.Buffer
	previous := slog.Default()
	defer slog.SetDefault(previous)
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	stop := config.meter.StartReporting()
	pool, err := config.openPool(false, true)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	var value string
	err = pool.QueryRow("SELECT ? AS synthetic_field", "sample-content").Scan(&value)
	pool.Close()
	stop()
	if err != nil || value != "sample-content" {
		t.Fatal("sample read failed")
	}
	for _, sensitive := range []string{config.Database, config.Socket, config.Password, value, "SELECT", "synthetic_field"} {
		if strings.Contains(output.String(), sensitive) {
			t.Fatal("unexpected user or connection data in traffic log")
		}
	}
	if !strings.Contains(output.String(), `"event":"database.contribution"`) || !strings.Contains(output.String(), `"SQL":2`) {
		t.Fatal("missing summary on shutdown")
	}
}

func TestDBTrafficRankingFallbackMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	config.meter = new(dbtraffic.Meter)
	main, err := config.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	storage, err := startTestStore(t, main, config.Target, key)
	if err != nil {
		t.Fatal(err)
	}
	defer storage.close()
	config.meter.Drain()
	if _, err := storage.listGroupRankings(t.Context(), time.Time{}, "", false); err != nil {
		t.Fatal(err)
	}
	for _, row := range config.meter.Drain().Rows {
		if row.Pool == "main" && row.Business == "ranking" && row.Kind == "read" && row.SQL > 0 && row.Received > 0 {
			return
		}
	}
	t.Fatal("ranking reads on fallback pool were not attributed")
}

type serverTraffic struct {
	Questions, Received, Sent, Connections, Flush, Uptime int64
}

type trafficObserver struct{ *sql.Conn }

func newTrafficObserver(t *testing.T) trafficObserver {
	t.Helper()
	admin, err := sql.Open("mysql", mysqlTestAdminConfig(t).FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	conn, err := admin.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return trafficObserver{conn}
}

func (observer trafficObserver) disconnectedSnapshot(t *testing.T, user string) serverTraffic {
	t.Helper()
	observer.waitForSessionState(t, `SELECT NOT EXISTS(
		SELECT 1 FROM performance_schema.threads WHERE PROCESSLIST_USER = ?
	)`, user)
	return observer.snapshot(t)
}

func (observer trafficObserver) waitForCheckIdle(t *testing.T, checkID uint64) {
	t.Helper()
	observer.waitForSessionState(t, `SELECT PROCESSLIST_COMMAND = 'Sleep'
		FROM performance_schema.threads WHERE PROCESSLIST_ID = ?`, checkID)
}

func (observer trafficObserver) waitForSessionState(t *testing.T, query string, target any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for {
		var ready bool
		if err := observer.QueryRowContext(ctx, query, target).Scan(&ready); err != nil {
			t.Fatalf("waiting for traffic session state: %v", err)
		}
		if ready {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func (observer trafficObserver) snapshot(t *testing.T) serverTraffic {
	t.Helper()
	var status serverTraffic
	rows, err := observer.QueryContext(t.Context(), `SELECT g.VARIABLE_NAME, CAST(g.VARIABLE_VALUE AS SIGNED) -
		IF(g.VARIABLE_NAME IN ('Questions','Bytes_received','Bytes_sent'), CAST(s.VARIABLE_VALUE AS SIGNED), 0)
		FROM performance_schema.global_status g LEFT JOIN performance_schema.session_status s USING(VARIABLE_NAME)
		WHERE g.VARIABLE_NAME IN ('Questions','Bytes_received','Bytes_sent','Connections','Flush_commands','Uptime')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	fields := map[string]*int64{"questions": &status.Questions, "bytes_received": &status.Received,
		"bytes_sent": &status.Sent, "connections": &status.Connections, "flush_commands": &status.Flush, "uptime": &status.Uptime}
	for rows.Next() {
		var name string
		var value int64
		if err := rows.Scan(&name, &value); err != nil {
			t.Fatal(err)
		}
		name = strings.ToLower(name)
		*fields[name] = value
		delete(fields, name)
	}
	if rows.Err() != nil || len(fields) != 0 {
		t.Fatalf("missing server counters: %v", fields)
	}
	return status
}
