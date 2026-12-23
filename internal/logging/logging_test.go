package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
)

func TestNewEmitsJSONAndFiltersLevels(t *testing.T) {
	var output bytes.Buffer
	logger, err := New("warn", &output)
	if err != nil {
		t.Fatal(err)
	}
	logger.Info("hidden", "event", "hidden")
	logger.Error("visible", "event", "visible", "count", 3)
	var record map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(output.Bytes()), &record); err != nil {
		t.Fatalf("logger output is not JSON: %s (%v)", output.String(), err)
	}
	if record["msg"] != "visible" || record["level"] != "ERROR" || record["event"] != "visible" || record["count"] != float64(3) {
		t.Fatalf("unexpected log record: %#v", record)
	}
	if strings.Contains(output.String(), "hidden") {
		t.Fatalf("filtered record appeared in output: %s", output.String())
	}
}

func TestErrorAttrsIncludesMySQLErrorCodeAndSQLState(t *testing.T) {
	err := fmtMySQLError()
	attrs := ErrorAttrs(err)
	encoded, marshalErr := json.Marshal(attrs)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	text := string(encoded)
	for _, expected := range []string{"mysql_code", "1054", "sqlstate", "42S22", "unknown column"} {
		if !strings.Contains(text, expected) {
			t.Fatalf("error attributes %s omit %q", text, expected)
		}
	}
}

func fmtMySQLError() error {
	return &mysql.MySQLError{Number: 1054, SQLState: [5]byte{'4', '2', 'S', '2', '2'}, Message: "unknown column"}
}

func TestHTTPLogsOnlyServerErrorsWithSanitizedPath(t *testing.T) {
	var output bytes.Buffer
	logger, err := New("info", &output)
	if err != nil {
		t.Fatal(err)
	}
	handler := HTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if RequestID(r.Context()) == "" {
			t.Error("request identifier missing from context")
		}
		w.WriteHeader(http.StatusInternalServerError)
		if _, err := w.Write([]byte("internal response body")); err != nil {
			t.Error(err)
		}
	}), logger)
	request := httptest.NewRequest(http.MethodGet, "/api/private?token=query-secret", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var record map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(output.Bytes()), &record); err != nil {
		t.Fatalf("middleware output is not JSON: %s (%v)", output.String(), err)
	}
	if record["event"] != "http.server_error" || record["method"] != http.MethodGet ||
		record["path"] != "/api/private" || record["status"] != float64(http.StatusInternalServerError) ||
		record["request_id"] == "" {
		t.Fatalf("unexpected HTTP error log: %#v", record)
	}
	if strings.Contains(output.String(), "query-secret") || strings.Contains(output.String(), "internal response body") {
		t.Fatalf("log contains query or response data: %s", output.String())
	}
	if RequestID(context.Background()) != "" {
		t.Fatal("request identifier unexpectedly present in unrelated context")
	}
}

func TestHTTPWrapperPreservesResponseControllerFlush(t *testing.T) {
	response := httptest.NewRecorder()
	handler := HTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("wrapped response writer does not implement http.Flusher")
		}
		flusher.Flush()
		controller := http.NewResponseController(w)
		if err := controller.Flush(); err != nil {
			t.Errorf("flush returned %v", err)
		}
	}), nil)
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/stream", nil))
	if !response.Flushed {
		t.Fatal("underlying response writer was not flushed")
	}
}
