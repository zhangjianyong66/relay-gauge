package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"relaygauge/internal/fingerprint"
	"relaygauge/internal/logging"
	"relaygauge/internal/relaygauge"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "-rollback-capability" {
		fmt.Println("relaygauge:estimate-only:v1")
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "fingerprint-verify" {
		if len(os.Args) != 2 || fingerprint.FingerprintVerifyCommand() != nil {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "fingerprint-score" || os.Args[1] == "--fingerprint-score") {
		if len(os.Args) != 2 {
			fmt.Fprintln(os.Stderr, "fingerprint-score does not accept command-line arguments")
			os.Exit(2)
		}
		packageDir, packageDigest := fingerprint.ParseEnvironment(os.Environ())
		os.Clearenv()
		if err := fingerprint.FingerprintScoreCommand(context.Background(), os.Stdin, os.Stdout, []string{packageDir, packageDigest}); err != nil {
			os.Exit(1)
		}
		return
	}
	addr := flag.String("listen", "127.0.0.1:8769", "HTTP 监听地址")
	defaultConfigDir := os.Getenv("RELAYGAUGE_CONFIG_DIR")
	if defaultConfigDir == "" {
		if configHome, err := os.UserConfigDir(); err == nil {
			defaultConfigDir = filepath.Join(configHome, "relaygauge")
		} else {
			defaultConfigDir = ".relaygauge"
		}
	}
	dir := flag.String("config-dir", defaultConfigDir, "凭据目录")
	secure := flag.Bool("secure-cookie", false, "在 HTTPS 反向代理后启用")
	checkRanking := flag.Bool("check-rankings", false, "只读对照同一快照的排名汇总和明细后退出")
	check := flag.Bool("check-db", false, "只读核对数据库连接、身份及主密钥后退出")
	enroll := flag.Bool("init-db-identity", false, "在已确认的目标库首次登记身份后退出")
	upgradeControl := flag.String("upgrade-control", "", "协调升级状态操作：prepare|stopped|ready|done|failed|status")
	upgradeRole := flag.String("upgrade-role", "", "协调升级节点：local|ecs2")
	buildDigest := flag.String("upgrade-build", "", "候选程序 SHA-256")
	logLevel := flag.String("log-level", "info", "日志级别：debug|info|warn|error")
	flag.Parse()
	logger, err := logging.New(*logLevel, os.Stderr)
	if err != nil {
		fallback, _ := logging.New("info", os.Stderr)
		logging.SetDefault(fallback)
		slog.Error("logging.initialize_failed", "event", "logging.initialize_failed", "error", err.Error())
		os.Exit(2)
	}
	logging.SetDefault(logger)
	if *checkRanking {
		if *upgradeControl != "" || *check || *enroll {
			slog.Error("排名校验不能与其他操作组合")
			os.Exit(2)
		}
		if err := relaygauge.CheckRankings(*dir); err != nil {
			slog.Error("ranking.check_failed", "error_type", fmt.Sprintf("%T", err))
			os.Exit(1)
		}
		return
	}
	if *upgradeControl != "" {
		output, err := relaygauge.RunUpgradeControl(*dir, *upgradeControl, *upgradeRole, *buildDigest)
		if err != nil {
			slog.Error("upgrade.control_failed", "event", "upgrade.control_failed", "error", err.Error())
			os.Exit(1)
		}
		if output != "" {
			fmt.Println(output)
		}
		return
	}
	if err := relaygauge.Run(*addr, *dir, *secure, *check, *enroll); err != nil {
		slog.Error("service.run_failed", "event", "service.run_failed", "error", err.Error())
		os.Exit(1)
	}
}
