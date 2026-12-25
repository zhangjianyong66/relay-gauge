package relaygauge

import (
	"context"
	cryptorand "crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"relaygauge/internal/dbtraffic"
)

var (
	upgradeDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

const upgradeStateTable = "relaygauge_billing_upgrade"

type billingUpgradeState struct {
	HandoffID  string
	LocalBuild string
	ECS2Build  string
	LocalState string
	ECS2State  string
	Failure    string
}

// RunUpgradeControl coordinates the two service hosts through the shared MySQL
// database. It never starts or stops application services.
func RunUpgradeControl(dir, operation, role, buildDigest string) (string, error) {
	if role != "local" && role != "ecs2" {
		return "", errors.New("升级节点必须是 local 或 ecs2。")
	}
	if operation == "prepare" && !upgradeDigestPattern.MatchString(buildDigest) {
		return "", errors.New("候选程序 SHA-256 格式无效。")
	}
	switch operation {
	case "prepare", "stopped", "ready", "done", "failed", "status":
	default:
		return "", errors.New("升级状态操作无效。")
	}

	settings, err := readMySQLSettings(dir)
	if err != nil {
		return "", err
	}
	keyData, err := os.ReadFile(filepath.Join(dir, "master-key"))
	if err != nil {
		return "", err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(keyData)))
	if err != nil || len(key) != 32 {
		return "", errors.New("主密钥 master-key 格式无效。")
	}
	settings.meter = new(dbtraffic.Meter)
	defer settings.meter.Report()()
	db, err := settings.openDatabase()
	if err != nil {
		return "", err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	store, err := connectStore(ctx, db, key)
	if err != nil {
		return "", err
	}
	defer store.conn.Close()
	if err := store.verifyDatabase(ctx, settings.Target); err != nil {
		return "", err
	}
	controller := billingUpgradeController{db: db}
	var handoffID string
	if operation == "prepare" {
		handoffID, err = controller.prepareAutomatic(ctx, role, buildDigest)
		if err != nil {
			return "", err
		}
	} else {
		state, err := controller.readCurrent(ctx)
		if err != nil {
			return "", err
		}
		handoffID = state.HandoffID
	}
	if operation == "failed" {
		if err := controller.fail(ctx, handoffID, role, "候选服务启动或健康检查失败"); err != nil {
			return "", err
		}
	} else if operation != "status" && operation != "prepare" {
		if operation == "stopped" {
			if err := controller.requireNoActiveBillingLease(ctx); err != nil {
				return "", err
			}
		}
		if err := controller.transition(ctx, handoffID, role, operation); err != nil {
			return "", err
		}
	}
	state, err := controller.read(ctx, handoffID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("local_state=%s ecs2_state=%s local_build=%s ecs2_build=%s failure=%s",
		state.LocalState, state.ECS2State, emptyAsDash(state.LocalBuild),
		emptyAsDash(state.ECS2Build), emptyAsDash(state.Failure)), nil
}

func emptyAsDash(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

type billingUpgradeController struct{ db *sql.DB }

func newBillingUpgradeID() (string, error) {
	var random [16]byte
	if _, err := cryptorand.Read(random[:]); err != nil {
		return "", err
	}
	return "upgrade-" + hex.EncodeToString(random[:]), nil
}

func (c billingUpgradeController) prepareAutomatic(ctx context.Context, role, digest string) (string, error) {
	if err := c.ensureTable(ctx); err != nil {
		return "", err
	}
	candidateID, err := newBillingUpgradeID()
	if err != nil {
		return "", err
	}
	if _, err := c.db.ExecContext(ctx, `INSERT IGNORE INTO `+upgradeStateTable+`
		(id,handoff_id,local_build,ecs2_build,local_state,ecs2_state,updated_at)
		VALUES (1, ?, NULL, NULL, 'pending', 'pending', UTC_TIMESTAMP(6))`, candidateID); err != nil {
		return "", err
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var state billingUpgradeState
	err = tx.QueryRowContext(ctx, `SELECT handoff_id, COALESCE(local_build,''), COALESCE(ecs2_build,''),
		local_state, ecs2_state, COALESCE(failure,'') FROM `+upgradeStateTable+` WHERE id=1 FOR UPDATE`).Scan(
		&state.HandoffID, &state.LocalBuild, &state.ECS2Build, &state.LocalState, &state.ECS2State, &state.Failure)
	if err != nil {
		return "", err
	}
	id := state.HandoffID
	buildChanged := (state.LocalBuild != "" && state.LocalBuild != digest) ||
		(state.ECS2Build != "" && state.ECS2Build != digest)
	preDeploy := upgradeStateBeforeReady(state.LocalState) && upgradeStateBeforeReady(state.ECS2State)
	if terminalUpgradeState(state) || (buildChanged && preDeploy) {
		id = candidateID
		if _, err := tx.ExecContext(ctx, `UPDATE `+upgradeStateTable+` SET handoff_id=?, local_build=NULL, ecs2_build=NULL,
			local_state='pending', ecs2_state='pending', failure=NULL, updated_at=UTC_TIMESTAMP(6) WHERE id=1`, id); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if err := c.prepare(ctx, id, role, digest); err != nil {
		return "", err
	}
	return id, nil
}

func upgradeStateBeforeReady(state string) bool {
	return state == "pending" || state == "prepared" || state == "stopped"
}

func (c billingUpgradeController) readCurrent(ctx context.Context) (billingUpgradeState, error) {
	if err := c.ensureTable(ctx); err != nil {
		return billingUpgradeState{}, err
	}
	var state billingUpgradeState
	err := c.db.QueryRowContext(ctx, `SELECT handoff_id, COALESCE(local_build,''), COALESCE(ecs2_build,''),
		local_state, ecs2_state, COALESCE(failure,'') FROM `+upgradeStateTable+` WHERE id=1`).Scan(
		&state.HandoffID, &state.LocalBuild, &state.ECS2Build, &state.LocalState, &state.ECS2State, &state.Failure)
	if errors.Is(err, sql.ErrNoRows) {
		return state, errors.New("尚无升级记录，请先运行 --stop。")
	}
	return state, err
}

func (c billingUpgradeController) ensureTable(ctx context.Context) error {
	_, err := c.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+upgradeStateTable+` (
		id TINYINT NOT NULL PRIMARY KEY,
		handoff_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		local_build CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
		ecs2_build CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
		local_state VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		ecs2_state VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		failure VARCHAR(255) NULL,
		updated_at DATETIME(6) NOT NULL,
		KEY relaygauge_billing_upgrade_updated (updated_at)
	) ENGINE=InnoDB`)
	if err != nil {
		return errors.New("无法创建共享升级交接记录表。")
	}
	return nil
}

func (c billingUpgradeController) prepare(ctx context.Context, id, role, digest string) error {
	if err := c.ensureTable(ctx); err != nil {
		return err
	}
	if _, err := c.db.ExecContext(ctx, `INSERT IGNORE INTO `+upgradeStateTable+`
		(id,handoff_id,local_build,ecs2_build,local_state,ecs2_state,updated_at)
		VALUES (1, ?, NULL, NULL, 'pending', 'pending', UTC_TIMESTAMP(6))`, id); err != nil {
		return err
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state billingUpgradeState
	err = tx.QueryRowContext(ctx, `SELECT handoff_id, COALESCE(local_build,''), COALESCE(ecs2_build,''),
		local_state, ecs2_state, COALESCE(failure,'') FROM `+upgradeStateTable+` WHERE id=1 FOR UPDATE`).Scan(
		&state.HandoffID, &state.LocalBuild, &state.ECS2Build, &state.LocalState, &state.ECS2State, &state.Failure)
	if err != nil {
		return err
	} else if state.HandoffID != id {
		if !terminalUpgradeState(state) {
			return errors.New("另一个升级仍在进行，请先完成或处理当前升级。")
		}
		_, err = tx.ExecContext(ctx, `UPDATE `+upgradeStateTable+` SET handoff_id=?, local_build=NULL, ecs2_build=NULL,
			local_state='pending', ecs2_state='pending', failure=NULL, updated_at=UTC_TIMESTAMP(6) WHERE id=1`, id)
		if err != nil {
			return err
		}
		state = billingUpgradeState{HandoffID: id, LocalState: "pending", ECS2State: "pending"}
	} else if state.Failure != "" {
		return errors.New("此升级已失败，请重新运行两端 --stop 开始新一轮升级。")
	}

	column, statusColumn := upgradeRoleColumns(role)
	currentDigest := state.LocalBuild
	if role == "ecs2" {
		currentDigest = state.ECS2Build
	}
	if currentDigest != "" && currentDigest != digest {
		return errors.New("本次升级的候选程序摘要与已登记版本不一致。")
	}
	otherDigest := state.ECS2Build
	if role == "ecs2" {
		otherDigest = state.LocalBuild
	}
	if otherDigest != "" && otherDigest != digest {
		return errors.New("本次升级两端候选程序 SHA-256 不一致。")
	}
	var currentState string
	if role == "local" {
		currentState = state.LocalState
	} else {
		currentState = state.ECS2State
	}
	if currentState != "pending" && currentState != "prepared" {
		if err := tx.Commit(); err != nil {
			return err
		}
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE `+upgradeStateTable+` SET `+column+`=?, `+statusColumn+`='prepared', updated_at=UTC_TIMESTAMP(6) WHERE id=1`, digest)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func terminalUpgradeState(state billingUpgradeState) bool {
	return state.Failure != "" || state.LocalState == "failed" || state.ECS2State == "failed" ||
		state.LocalState == "done" && state.ECS2State == "done"
}

func upgradeRoleColumns(role string) (buildColumn, stateColumn string) {
	if role == "ecs2" {
		return "ecs2_build", "ecs2_state"
	}
	return "local_build", "local_state"
}

func (c billingUpgradeController) transition(ctx context.Context, id, role, operation string) error {
	if err := c.ensureTable(ctx); err != nil {
		return err
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	state, err := readUpgradeState(ctx, tx, id)
	if err != nil {
		return err
	}
	if state.Failure != "" || state.LocalState == "failed" || state.ECS2State == "failed" {
		return errors.New("共享升级交接已失败，候选服务必须保持停止。")
	}
	myState, peerState := state.LocalState, state.ECS2State
	column := "local_state"
	if role == "ecs2" {
		myState, peerState, column = state.ECS2State, state.LocalState, "ecs2_state"
	}
	var next string
	switch operation {
	case "stopped":
		if myState == "stopped" || myState == "ready" || myState == "done" {
			return tx.Commit()
		}
		if myState != "prepared" {
			return errors.New("本节点尚未完成候选版本预检。")
		}
		next = "stopped"
	case "ready":
		if myState == "ready" || myState == "done" {
			return tx.Commit()
		}
		if myState != "stopped" || (peerState != "stopped" && peerState != "ready" && peerState != "done") {
			return errors.New("两端旧服务尚未全部停止。")
		}
		next = "ready"
	case "done":
		if myState == "done" {
			return tx.Commit()
		}
		if myState != "ready" || (peerState != "ready" && peerState != "done") {
			return errors.New("两端候选服务尚未全部通过健康检查。")
		}
		// The final host to pass health checks closes the shared handoff for
		// both hosts. This supports the documented sequential deployment flow.
		if _, err := tx.ExecContext(ctx, `UPDATE `+upgradeStateTable+` SET local_state='done', ecs2_state='done', updated_at=UTC_TIMESTAMP(6) WHERE id=1`); err != nil {
			return err
		}
		return tx.Commit()
	default:
		return errors.New("升级状态转换无效。")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE `+upgradeStateTable+` SET `+column+`=?, updated_at=UTC_TIMESTAMP(6) WHERE id=1`, next); err != nil {
		return err
	}
	return tx.Commit()
}

func (c billingUpgradeController) fail(ctx context.Context, id, role, message string) error {
	if err := c.ensureTable(ctx); err != nil {
		return err
	}
	column := "local_state"
	if role == "ecs2" {
		column = "ecs2_state"
	}
	result, err := c.db.ExecContext(ctx, `UPDATE `+upgradeStateTable+` SET `+column+`='failed', failure=?, updated_at=UTC_TIMESTAMP(6)
		WHERE id=1 AND handoff_id=? AND failure IS NULL AND (local_state <> 'done' OR ecs2_state <> 'done')`, message, id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		state, readErr := c.read(ctx, id)
		if readErr == nil && state.Failure != "" {
			return nil
		}
		if readErr == nil && state.LocalState == "done" && state.ECS2State == "done" {
			return errors.New("两端已完成升级，不能将交接标记为失败。")
		}
		return readErr
	}
	return nil
}

type upgradeQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readUpgradeState(ctx context.Context, q upgradeQuerier, id string) (billingUpgradeState, error) {
	var state billingUpgradeState
	err := q.QueryRowContext(ctx, `SELECT handoff_id, COALESCE(local_build,''), COALESCE(ecs2_build,''),
		local_state, ecs2_state, COALESCE(failure,'') FROM `+upgradeStateTable+` WHERE id=1 AND handoff_id=? FOR UPDATE`, id).Scan(
		&state.HandoffID, &state.LocalBuild, &state.ECS2Build, &state.LocalState, &state.ECS2State, &state.Failure)
	if errors.Is(err, sql.ErrNoRows) {
		return state, errors.New("未找到当前升级记录，请先运行两端 --stop。")
	}
	return state, err
}

func (c billingUpgradeController) read(ctx context.Context, id string) (billingUpgradeState, error) {
	if err := c.ensureTable(ctx); err != nil {
		return billingUpgradeState{}, err
	}
	var state billingUpgradeState
	err := c.db.QueryRowContext(ctx, `SELECT handoff_id, COALESCE(local_build,''), COALESCE(ecs2_build,''),
		local_state, ecs2_state, COALESCE(failure,'') FROM `+upgradeStateTable+` WHERE id=1 AND handoff_id=?`, id).Scan(
		&state.HandoffID, &state.LocalBuild, &state.ECS2Build, &state.LocalState, &state.ECS2State, &state.Failure)
	if errors.Is(err, sql.ErrNoRows) {
		return state, errors.New("未找到当前升级记录，请先运行两端 --stop。")
	}
	return state, err
}

func (c billingUpgradeController) requireNoActiveBillingLease(ctx context.Context) error {
	var tableExists int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema=DATABASE() AND table_name='codex_relay_billing'`).Scan(&tableExists); err != nil {
		return errors.New("无法检查账单 worker 租约。")
	}
	if tableExists == 0 {
		return nil
	}
	var active int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM codex_relay_billing
		WHERE lease_owner IS NOT NULL AND lease_until > UTC_TIMESTAMP(6)`).Scan(&active); err != nil {
		return errors.New("无法读取账单 worker 租约。")
	}
	if active != 0 {
		return fmt.Errorf("仍有 %d 个有效账单 worker 租约，等待其到期后再继续。", active)
	}
	return nil
}
