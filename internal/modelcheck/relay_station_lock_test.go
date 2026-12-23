package modelcheck

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"modelcheck/internal/relayprotocol"
)

type delayedRelayConn struct {
	net.Conn
	delay *atomic.Int64
}

func (c delayedRelayConn) Read(p []byte) (int, error) {
	time.Sleep(time.Duration(c.delay.Load()))
	return c.Conn.Read(p)
}

func TestNekoSyncWithMySQLLatency(t *testing.T) {
	parallelDatabaseTest(t)
	for _, ms := range []int{30, 36, 42, 55} {
		t.Run(fmt.Sprintf("%dms", ms), func(t *testing.T) {
			t.Parallel()
			_, db := openRelayTestStore(t)
			target := preflightTestTarget(t, db)
			cfg := mysql.NewConfig()
			cfg.Net, cfg.Addr = "unix", target.Socket
			cfg.DBName, cfg.User, cfg.Passwd = target.Database, target.User, target.Password
			var delay atomic.Int64
			cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				return delayedRelayConn{conn, &delay}, nil
			}
			connector, err := mysql.NewConnector(cfg)
			if err != nil {
				t.Fatal(err)
			}
			pool := sql.OpenDB(connector)
			t.Cleanup(func() { pool.Close() })
			service := newRelayService(secondRelayTestStore(t, pool))
			input := importNekoTestGroups(t, service)
			// Only the resync should incur remote MySQL latency.
			delay.Store(int64(time.Duration(ms) * time.Millisecond))
			defer delay.Store(0)
			input.StationOwner = "manual"
			key := browserStationKey{owner: input.StationOwner, connectionID: input.ConnectionID}
			if ready, err := service.renewBrowserStation(key, ""); err != nil || !ready {
				t.Fatalf("start station lease: ready=%v, err=%v", ready, err)
			}
			defer service.releaseBrowserStation(key, "")

			for i, want := range []float64{0.12, 0.25, 0.048} {
				group := &input.Groups[i]
				group.Multiplier = &want
				input.GroupIDs = []string{group.ID}
				for _, action := range []string{"prepare", "sync"} {
					value, err := service.browserRelay(t.Context(), action, input)
					if err != nil {
						t.Fatalf("%s %s: %v", action, group.Name, err)
					}
					results := value.(browserRelayResponse).Results
					if len(results) != 1 || !results[0].OK || results[0].GroupID != group.ID {
						t.Fatalf("%s %s: %+v", action, group.Name, results)
					}
				}
				var got float64
				err := db.QueryRowContext(t.Context(), `SELECT q.multiplier FROM relay_group_quotes q
					JOIN station_groups g ON g.id = q.group_id WHERE g.station_id = ? AND g.name = ?`,
					input.StationID, group.Name).Scan(&got)
				if err != nil || got != want {
					t.Fatalf("%s quote = %v, want %v, err=%v", group.Name, got, want, err)
				}
			}
		})
	}
}

func importNekoTestGroups(t *testing.T, service *relayService) browserRelayRequest {
	t.Helper()
	scenario := &relayScenario{t: t, models: make(map[string][]string)}
	service.factory = func(string, string) (relayprotocol.Protocol, error) { return scenario, nil }
	input := browserRelayRequest{AccountID: "browser:aff:" + strings.Repeat("a", 64), Keys: []browserRelayKey{}}
	initial := 1.0
	for _, name := range []string{"pro-a", "pro-b", "pro-c"} {
		input.Groups = append(input.Groups, browserRelayGroup{ID: name, Name: name, Multiplier: &initial})
	}
	value, err := service.browserRelay(t.Context(), "prepare", input)
	if err != nil {
		t.Fatal(err)
	}
	prepared := value.(browserRelayResponse)
	input.ConnectionID = prepared.ConnectionID
	for i, plan := range prepared.Create {
		input.Keys = append(input.Keys, browserRelayKey{ID: fmt.Sprint(i + 1), Name: plan.Name, GroupID: plan.GroupID})
		scenario.models[plan.APIKey] = []string{"gpt-5"}
	}
	value, err = service.browserRelay(t.Context(), "sync", input)
	if err != nil {
		t.Fatal(err)
	}
	saved := value.(browserRelayResponse)
	if len(saved.Results) != len(input.Groups) || saved.StationID == 0 {
		t.Fatalf("initial import: %+v", saved.Results)
	}
	for _, result := range saved.Results {
		if !result.OK {
			t.Fatalf("initial import: %+v", result)
		}
	}
	input.StationID = saved.StationID
	return input
}

// A page heartbeat and the next request may arrive while a save spans several
// background checks. None may use the session running the transaction.
func TestRelayStationChecksDuringTransactionMySQL(t *testing.T) {
	s, _ := openRelayTestStore(t)
	service := newRelayService(s)
	key := browserStationKey{owner: "manual", connectionID: 1}
	if ready, err := service.renewBrowserStation(key, "session"); err != nil || !ready {
		t.Fatalf("station lease: %v, %v", ready, err)
	}
	defer service.releaseBrowserStation(key, "session")
	ctx, release, err := service.useBrowserStation(t.Context(), key, "session")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	err = s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if ready, err := service.renewBrowserStation(key, "session", true); err != nil || !ready {
			return fmt.Errorf("heartbeat during save: %v, %v", ready, err)
		}
		_, done, err := service.useBrowserStation(ctx, key, "session")
		if err != nil {
			return err
		}
		done()
		_, err = tx.ExecContext(ctx, "SELECT SLEEP(2.3)")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRelayStationLosesInstanceLockMySQL(t *testing.T) {
	s, _ := openRelayTestStore(t)
	lock, err := newRelayService(s).lockRelayStation(t.Context(), 1, false)
	if err != nil || lock == nil {
		t.Fatalf("station lock: %v", err)
	}
	defer lock.release()
	ctx, cancel := lock.stationContext(t.Context())
	defer cancel()
	if err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return releaseLock(ctx, conn, instanceLockPrefix+s.instanceID)
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("station task survived loss of the instance lock")
	}
}
