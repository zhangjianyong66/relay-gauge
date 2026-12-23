package modelcheck

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestBillingUpgradeRequiresBothHostsAtEachGateMySQL(t *testing.T) {
	db := newTestDatabase(t)
	controller := billingUpgradeController{db: db}
	ctx := context.Background()
	localBuild, ecs2Build := strings.Repeat("a", 64), strings.Repeat("a", 64)
	var prepare sync.WaitGroup
	errors := make(chan error, 2)
	for _, item := range []struct{ role, digest string }{{"local", localBuild}, {"ecs2", ecs2Build}} {
		prepare.Add(1)
		go func(role, digest string) {
			defer prepare.Done()
			errors <- controller.prepare(ctx, "20261215-test-1", role, digest)
		}(item.role, item.digest)
	}
	prepare.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := controller.transition(ctx, "20261215-test-1", "local", "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := controller.transition(ctx, "20261215-test-1", "local", "ready"); err == nil {
		t.Fatal("local candidate started before ECS2 confirmed shutdown")
	}
	if err := controller.transition(ctx, "20261215-test-1", "ecs2", "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := controller.transition(ctx, "20261215-test-1", "local", "ready"); err != nil {
		t.Fatal(err)
	}
	if err := controller.transition(ctx, "20261215-test-1", "local", "done"); err == nil {
		t.Fatal("local marked complete before ECS2 health check")
	}
	if err := controller.transition(ctx, "20261215-test-1", "ecs2", "ready"); err != nil {
		t.Fatal(err)
	}
	if err := controller.transition(ctx, "20261215-test-1", "local", "done"); err != nil {
		t.Fatal(err)
	}
	state, err := controller.read(ctx, "20261215-test-1")
	if err != nil || state.LocalState != "done" || state.ECS2State != "done" {
		t.Fatalf("sequential completion state = %#v, %v", state, err)
	}
	if err := controller.transition(ctx, "20261215-test-1", "ecs2", "done"); err != nil {
		t.Fatal(err)
	}
	state, err = controller.read(ctx, "20261215-test-1")
	if err != nil || state.LocalState != "done" || state.ECS2State != "done" {
		t.Fatalf("upgrade state = %#v, %v", state, err)
	}
	if err := controller.fail(ctx, "20261215-test-1", "local", "late failure"); err == nil {
		t.Fatal("changed a completed handoff to failed")
	}
}

func TestBillingUpgradeRejectsBuildMismatchAndRequiresNewIDAfterFailureMySQL(t *testing.T) {
	db := newTestDatabase(t)
	controller := billingUpgradeController{db: db}
	ctx := context.Background()
	if err := controller.prepare(ctx, "first", "local", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if err := controller.prepare(ctx, "first", "ecs2", strings.Repeat("b", 64)); err == nil {
		t.Fatal("accepted different builds")
	}
	if err := controller.fail(ctx, "first", "local", "candidate failed"); err != nil {
		t.Fatal(err)
	}
	if err := controller.prepare(ctx, "first", "local", strings.Repeat("a", 64)); err == nil {
		t.Fatal("reused failed handoff")
	}
	if err := controller.prepare(ctx, "second", "local", strings.Repeat("c", 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := controller.read(ctx, "first"); err == nil {
		t.Fatal("stale handoff ID remained current")
	}
}

func TestBillingUpgradeWaitsForWorkerLeaseMySQL(t *testing.T) {
	db := newTestDatabase(t)
	controller := billingUpgradeController{db: db}
	ctx := context.Background()
	if _, err := db.Exec(`CREATE TABLE codex_relay_billing (lease_owner VARCHAR(32), lease_until DATETIME(6))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_billing VALUES ('worker', DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 5 SECOND))`); err != nil {
		t.Fatal(err)
	}
	if err := controller.requireNoActiveBillingLease(ctx); err == nil {
		t.Fatal("allowed stop with a live worker lease")
	}
	if _, err := db.Exec(`UPDATE codex_relay_billing SET lease_until=DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 1 SECOND)`); err != nil {
		t.Fatal(err)
	}
	if err := controller.requireNoActiveBillingLease(ctx); err != nil {
		t.Fatalf("expired lease blocked stop: %v", err)
	}
}

func TestBillingUpgradeControlVerifiesDatabaseAndReportsSharedStateMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := []byte(strings.Repeat("k", 32))
	config := preflightTestTarget(t, db)
	enrollTestDatabase(t, db, key)
	dir := writePreflightTestConfig(t, config, fmt.Sprintf("%x", key))
	digest := strings.Repeat("a", 64)
	for _, role := range []string{"local", "ecs2"} {
		if _, err := RunUpgradeControl(dir, "prepare", role, digest); err != nil {
			t.Fatal(err)
		}
	}
	output, err := RunUpgradeControl(dir, "status", "local", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"local_state=prepared", "ecs2_state=prepared", "local_build=" + digest, "ecs2_build=" + digest} {
		if !strings.Contains(output, want) {
			t.Fatalf("status %q does not contain %q", output, want)
		}
	}
	if strings.Contains(output, "handoff_id=") {
		t.Fatalf("status output exposes an operator-supplied handoff ID: %q", output)
	}
}
