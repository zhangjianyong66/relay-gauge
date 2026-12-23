package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"modelcheck/internal/logging"
	"modelcheck/internal/modelcheck"
)

func main() {
	addr := flag.String("listen", "127.0.0.1:8769", "HTTP 监听地址")
	defaultConfigDir := os.Getenv("MODELCHECK_CONFIG_DIR")
	if defaultConfigDir == "" {
		if configHome, err := os.UserConfigDir(); err == nil {
			defaultConfigDir = filepath.Join(configHome, "modelcheck")
		} else {
			defaultConfigDir = ".modelcheck"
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
		if err := modelcheck.CheckRankings(*dir); err != nil {
			slog.Error("ranking.check_failed", "error_type", fmt.Sprintf("%T", err))
			os.Exit(1)
		}
		return
	}
	if *upgradeControl != "" {
		output, err := modelcheck.RunUpgradeControl(*dir, *upgradeControl, *upgradeRole, *buildDigest)
		if err != nil {
			slog.Error("upgrade.control_failed", "event", "upgrade.control_failed", "error", err.Error())
			os.Exit(1)
		}
		if output != "" {
			fmt.Println(output)
		}
		return
	}
	if err := modelcheck.Run(*addr, *dir, *secure, *check, *enroll); err != nil {
		slog.Error("service.run_failed", "event", "service.run_failed", "error", err.Error())
		os.Exit(1)
	}
}
