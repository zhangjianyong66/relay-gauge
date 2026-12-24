package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"

	"relaygauge/internal/logging"
	"relaygauge/internal/testupstream"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8780", "HTTP 回环监听地址，端口 0 自动分配")
	config := flag.String("config", "testdata/test-upstream.json", "场景配置 JSON 文件")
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
	cfg, err := testupstream.Load(*config)
	if err != nil {
		slog.Error("test_upstream.configuration_failed", "event", "test_upstream.configuration_failed", "error", err.Error())
		os.Exit(1)
	}
	handler, err := testupstream.NewHandler(cfg)
	if err != nil {
		slog.Error("test_upstream.startup_failed", "event", "test_upstream.startup_failed", "error", err.Error())
		os.Exit(1)
	}
	listener, err := testupstream.ListenLoopback(*listen)
	if err != nil {
		slog.Error("test_upstream.serve_failed", "event", "test_upstream.serve_failed", "error", err.Error())
		os.Exit(1)
	}
	server := &http.Server{Handler: handler}
	slog.Info("test_upstream.listening", "event", "test_upstream.listening", "address", listener.Addr().String())
	if err := server.Serve(listener); err != nil {
		slog.Error("test_upstream.serve_failed", "event", "test_upstream.serve_failed", "error", err.Error())
		os.Exit(1)
	}
}
