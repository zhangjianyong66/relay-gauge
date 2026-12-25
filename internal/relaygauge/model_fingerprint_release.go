package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"relaygauge/internal/dubiaspackage"
	"relaygauge/internal/fingerprint"
)

type fingerprintRelease struct {
	fingerprintPackageView
	nodes     string
	liveNodes string
	previous  string
	revoked   bool
	updated   time.Time
}

func (s *store) readFingerprintRelease(ctx context.Context, tx *sql.Tx) (fingerprintRelease, error) {
	var current fingerprintRelease
	err := tx.QueryRowContext(ctx, `SELECT c.enabled,COALESCE(c.package_version,''),COALESCE(c.package_digest,''),COALESCE(r.nodes,''),COALESCE(r.previous_version,''),COALESCE(r.revoked,0),c.updated_at
 FROM model_fingerprint_control c LEFT JOIN model_fingerprint_releases r ON r.version=c.package_version COLLATE ascii_bin AND r.digest=c.package_digest AND r.activated WHERE c.id=1`).Scan(&current.Enabled, &current.Version, &current.Digest, &current.nodes, &current.previous, &current.revoked, &current.updated)
	if err == nil && current.nodes != "" && current.Enabled {
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(GROUP_CONCAT(node_id ORDER BY node_id),'')
 FROM model_fingerprint_active_nodes WHERE (node_id<>? OR instance_id=?)
 AND IS_FREE_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii),instance_id))=0`, s.nodeID, s.instanceID, instanceLockPrefix).Scan(&current.liveNodes)
	}
	return current, err
}

func (active fingerprintRelease) ready() bool {
	return active.Enabled && active.nodes != "" && active.liveNodes == active.nodes && !active.revoked
}

func (s *store) localFingerprintRelease(active fingerprintRelease) (fingerprintPackage, fingerprintRunner) {
	if !active.Enabled || active.revoked {
		return fingerprintPackage{}, nil
	}
	if active.Digest == "" && active.Version == "" && s.fingerprintRunner != nil && s.fingerprintPackage.Digest == "" && len(s.fingerprintPackage.Candidates) > 0 && fingerprintVersion.MatchString(s.fingerprintPackage.Version) {
		return s.fingerprintPackage, s.fingerprintRunner
	}
	pkg, ok := s.fingerprintPackages[active.Version]
	if !ok || !active.ready() || active.nodes != s.fingerprintNodes || pkg.Digest != active.Digest || len(pkg.Candidates) == 0 || dubiaspackage.Verify(pkg.Directory, pkg.Digest, false) != nil {
		return fingerprintPackage{}, nil
	}
	return pkg, configuredFingerprintRunnerWithPreflight(pkg.Directory, pkg.Digest, s.validateFingerprintRelease)
}

func (s *store) fingerprintPackageStatus() fingerprintPackageView {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed {
		return fingerprintPackageView{}
	}
	var status fingerprintPackageView
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		active, err := s.readFingerprintRelease(ctx, tx)
		if err != nil {
			return err
		}
		status = active.fingerprintPackageView
		_, runner := s.localFingerprintRelease(active)
		status.Enabled = runner != nil
		if s.fingerprintNodes == "" {
			return nil
		}
		status.Required = len(strings.Split(s.fingerprintNodes, ","))
		return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),''),COUNT(*) FROM model_fingerprint_ready WHERE checked_at>=CURRENT_TIMESTAMP(3)-INTERVAL 60 SECOND AND IS_FREE_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii),instance_id))=0`, instanceLockPrefix).Scan(&status.Pending, &status.Ready)
	})
	if err != nil {
		return fingerprintPackageView{}
	}
	return status
}

func verifyFingerprintRelease(ctx context.Context, pkg fingerprintPackage) (fingerprintPackage, error) {
	invalid := validationError("模型指纹发布包未通过独立校验。")
	client := fingerprint.Client{PackageDir: pkg.Directory, PackageDigest: pkg.Digest}
	if client.Verify(ctx) != nil {
		return fingerprintPackage{}, invalid
	}
	data, err := os.ReadFile(filepath.Join(pkg.Directory, dubiaspackage.QuestionsName))
	var questions []fingerprintChallenge
	if err != nil || json.Unmarshal(data, &questions) != nil || !slices.Equal(questions, fingerprintChallenges) {
		return fingerprintPackage{}, invalid
	}
	candidates, calibrated, err := fingerprint.PackageCandidates(pkg.Directory)
	if err != nil {
		return fingerprintPackage{}, invalid
	}
	metadata, err := fingerprint.PackageCandidateMetadata(pkg.Directory)
	if err != nil || len(metadata) != len(candidates) {
		return fingerprintPackage{}, invalid
	}
	pkg.Metadata = make([]fingerprintCandidateMetadata, len(metadata))
	for index, candidate := range metadata {
		if candidate.ID != candidates[index] {
			return fingerprintPackage{}, invalid
		}
		pkg.Metadata[index] = fingerprintCandidateMetadata(candidate)
	}
	pkg.Candidates, pkg.Calibrated = candidates, calibrated
	return pkg, nil
}

func (s *store) switchFingerprintPackage(input fingerprintPackage) error {
	return s.prepareFingerprintRelease(input, false)
}

func (s *store) rollbackFingerprintPackage() error {
	return s.prepareFingerprintRelease(fingerprintPackage{}, true)
}

func (s *store) prepareFingerprintRelease(input fingerprintPackage, rollback bool) error {
	if !s.fingerprintVerifyMu.TryLock() {
		return validationError("本节点正在复核发布包。")
	}
	defer s.fingerprintVerifyMu.Unlock()
	var before fingerprintRelease
	if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		before, err = s.readFingerprintRelease(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	if rollback {
		if !before.Enabled || before.previous == "" {
			return validationError("没有可回退的模型指纹发布包。")
		}
		input.Version = before.previous
	}
	s.queueMu.Lock()
	pkg, ok := s.fingerprintPackages[input.Version]
	nodes := s.fingerprintNodes
	s.queueMu.Unlock()
	if !ok || (input.Directory != "" && input.Directory != pkg.Directory) || (input.Digest != "" && input.Digest != pkg.Digest) {
		return validationError("模型指纹发布包未经独立审核与回放。")
	}
	verified, verifyErr := verifyFingerprintRelease(s.ctx, pkg)
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return errStoreUnavailable
	}
	current := s.fingerprintPackages[input.Version]
	if current.Directory != pkg.Directory || current.Digest != pkg.Digest || nodes != s.fingerprintNodes {
		return validationError("发布清单已变化，请复核。")
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		if verifyErr != nil {
			s.fingerprintPackages[input.Version] = fingerprintPackage{Directory: pkg.Directory, Digest: pkg.Digest, Version: pkg.Version}
			_, err := tx.ExecContext(ctx, `DELETE FROM model_fingerprint_ready WHERE node_id=?`, s.nodeID)
			return err
		}
		active, err := s.readFingerprintRelease(ctx, tx)
		if err != nil {
			return err
		}
		if active != before || active.nodes != "" && active.nodes != s.fingerprintNodes {
			return validationError("发布状态或节点清单已变化，请复核。")
		}
		if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO model_fingerprint_releases(version,digest,nodes) VALUES (?,?,?)`, pkg.Version, pkg.Digest, s.fingerprintNodes); err != nil {
			return err
		}
		var allowed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM model_fingerprint_releases WHERE version=? AND digest=? AND nodes=? AND NOT revoked AND NOT EXISTS(SELECT 1 FROM model_fingerprint_releases denied WHERE denied.revoked AND denied.digest=?))`, pkg.Version, pkg.Digest, s.fingerprintNodes, pkg.Digest).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return validationError("发布包已撤销或版本绑定不一致。")
		}
		if active.ready() && active.Version == pkg.Version {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM model_fingerprint_ready WHERE version<>? OR rollback_vote<>? OR checked_at<CURRENT_TIMESTAMP(3)-INTERVAL 60 SECOND`, pkg.Version, rollback); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `REPLACE INTO model_fingerprint_ready(node_id,instance_id,version,rollback_vote) VALUES (?,?,?,?)`, s.nodeID, s.instanceID, pkg.Version, rollback); err != nil {
			return err
		}
		var nodes string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(GROUP_CONCAT(node_id ORDER BY node_id),'') FROM model_fingerprint_ready WHERE IS_FREE_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii),instance_id))=0`, instanceLockPrefix).Scan(&nodes); err != nil {
			return err
		}
		if nodes != s.fingerprintNodes {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM model_fingerprint_active_nodes`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO model_fingerprint_active_nodes(node_id,instance_id) SELECT node_id,instance_id FROM model_fingerprint_ready`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_releases SET activated=1,previous_version=IF(version=?,previous_version,NULLIF(?,'')) WHERE version=?`, active.Version, active.Version, pkg.Version); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_control SET enabled=1,package_version=?,package_digest=? WHERE id=1`, pkg.Version, pkg.Digest); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM model_fingerprint_ready`)
		return err
	})
	if err != nil {
		return err
	}
	if verifyErr != nil {
		return verifyErr
	}
	s.fingerprintPackages[pkg.Version] = verified
	return nil
}

func (s *store) validateFingerprintRelease(task fingerprintTask) error {
	if err := s.validateFingerprintTask(task); err != nil {
		return err
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var valid bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM model_fingerprint_releases r JOIN model_fingerprint_control c ON c.id=1 WHERE c.enabled AND r.version=? AND r.digest=? AND r.activated AND NOT r.revoked AND NOT EXISTS(SELECT 1 FROM model_fingerprint_cancel_requests WHERE run_id=?))`, task.Package.Version, task.Package.Digest, task.ID).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return validationError("模型指纹发布包已停用或撤销。")
		}
		return nil
	})
}

func (s *store) revokeFingerprintPackage(version string) error {
	if !fingerprintVersion.MatchString(version) {
		return validationError("发布包版本无效。")
	}
	return s.stopFingerprintRelease(version, "模型指纹发布包已撤销。")
}

func (s *store) disableFingerprintPackage() error {
	return s.stopFingerprintRelease("", "模型指纹旁证已紧急停用。")
}

func (s *store) stopFingerprintRelease(version, reason string) error {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return errStoreUnavailable
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		if version != "" {
			var digest string
			if err := tx.QueryRowContext(ctx, `SELECT digest FROM model_fingerprint_releases WHERE version=?`, version).Scan(&digest); err != nil {
				return validationError("发布包不存在。")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_releases SET revoked=1 WHERE digest=?`, digest); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_control SET enabled=0,updated_at=CURRENT_TIMESTAMP(3) WHERE id=1`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM model_fingerprint_ready`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO model_fingerprint_stops(run_id,reason)
 SELECT id,? FROM model_fingerprint_runs WHERE status IN ('queued','running') AND (?='' OR package_version COLLATE ascii_bin IN (SELECT version FROM model_fingerprint_releases WHERE revoked)) AND NOT EXISTS(SELECT 1 FROM model_fingerprint_cancel_requests WHERE run_id=model_fingerprint_runs.id)`, reason, version); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO model_fingerprint_cancel_requests(run_id) SELECT id FROM model_fingerprint_runs JOIN model_fingerprint_stops ON run_id=id WHERE status='running'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs JOIN model_fingerprint_stops ON run_id=id SET status='error',error=reason,finished_at=CURRENT_TIMESTAMP(3) WHERE status='queued'`)
		return err
	})
	if err == nil && version == "" {
		clear(s.fingerprintPending)
		for _, cancel := range s.fingerprintCancels {
			cancel()
		}
	}
	s.wakeScheduler()
	return err
}
