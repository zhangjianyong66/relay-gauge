package modelcheck

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestSharedDatabaseStartupMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{42}, 32)
	target := enrollTestDatabase(t, db, key)
	connect := func() *store {
		t.Helper()
		s, err := connectStore(t.Context(), db, key)
		if err != nil {
			t.Fatal(err)
		}
		conn := s.conn
		t.Cleanup(func() { discardConnection(conn) })
		if err := s.verifyDatabase(t.Context(), target); err != nil {
			t.Fatal(err)
		}
		return s
	}

	legacy, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { discardConnection(legacy) })
	digest := sha256.Sum256([]byte(target.Database))
	legacyLock := fmt.Sprintf("pelican-benchmark:%x", digest[:20])
	var acquired int
	if err := legacy.QueryRowContext(t.Context(), "SELECT GET_LOCK(?, 0)", legacyLock).Scan(&acquired); err != nil || acquired != 1 {
		t.Fatalf("旧版取得整库锁结果为 %d，错误为 %v", acquired, err)
	}

	blocked := connect()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	err = blocked.start(ctx, target.Database)
	cancel()
	if err == nil {
		t.Cleanup(blocked.close)
		t.Fatal("旧版持有整库锁时新版启动成功")
	}
	if tables := preflightTestRows(t, db, "SHOW TABLES"); !slices.Equal(tables, []string{"modelcheck_database_identity"}) {
		t.Fatalf("旧版持锁时新版已启动迁移，当前数据库表为 %v", tables)
	}
	if err := releaseLock(t.Context(), legacy, legacyLock); err != nil {
		t.Fatal(err)
	}

	instances := [2]*store{connect(), connect()}
	ctx, cancel = context.WithTimeout(t.Context(), storeTimeout)
	defer cancel()
	ready := make(chan struct{})
	var started sync.WaitGroup
	var startErrors [2]error
	for i, instance := range instances {
		started.Go(func() {
			<-ready
			startErrors[i] = instance.start(ctx, target.Database)
		})
	}
	close(ready)
	started.Wait()
	for i, instance := range instances {
		if err := startErrors[i]; err != nil {
			t.Errorf("新版实例 %d 启动失败，错误为 %v", i+1, err)
			continue
		}
		t.Cleanup(instance.close)
		if _, err := instance.state(); err != nil {
			t.Errorf("新版实例 %d 读取共享库失败，错误为 %v", i+1, err)
		}
	}
	var owner sql.NullInt64
	if err := legacy.QueryRowContext(t.Context(), "SELECT IS_USED_LOCK(?)", legacyLock).Scan(&owner); err != nil || owner.Valid {
		t.Errorf("初始化结束后的整库锁持有者为 %v，错误为 %v", owner, err)
	}
}
