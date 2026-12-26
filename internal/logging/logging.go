// Package logging contains the process-wide structured logging setup and
// request context helpers used by RelayGauge services.
package logging

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

type requestIDKey struct{}

// New creates the JSON logger used by RelayGauge processes.
func New(level string, output io.Writer) (*slog.Logger, error) {
	var minimum slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		minimum = slog.LevelDebug
	case "info", "":
		minimum = slog.LevelInfo
	case "warn", "warning":
		minimum = slog.LevelWarn
	case "error":
		minimum = slog.LevelError
	default:
		return nil, fmt.Errorf("无效日志级别 %q，请使用 debug、info、warn 或 error", level)
	}
	if output == nil {
		output = os.Stderr
	}
	return slog.New(slog.NewJSONHandler(output, &slog.HandlerOptions{Level: minimum})), nil
}

// SetDefault installs logger for slog and adapts the standard log package to
// the same JSON handler.
func SetDefault(logger *slog.Logger) {
	if logger == nil {
		return
	}
	slog.SetDefault(logger)
}

// WithRequestID adds the internal HTTP request identifier to a context.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, requestID)
}

// RequestID returns the internal HTTP request identifier in ctx, if present.
func RequestID(ctx context.Context) string {
	requestID, _ := ctx.Value(requestIDKey{}).(string)
	return requestID
}

// ErrorAttrs returns a safe, structured error representation. MySQL errors
// include their numeric code and SQLSTATE. The driver error does not include
// bound query arguments.
func ErrorAttrs(err error) []any {
	if err == nil {
		return nil
	}
	return append([]any{"error", err.Error()}, ErrorMetadata(err)...)
}

func ErrorMetadata(err error) []any {
	attrs := []any{"error_type", fmt.Sprintf("%T", err)}
	var mysqlError *mysql.MySQLError
	if errors.As(err, &mysqlError) {
		attrs = append(attrs, "mysql_code", mysqlError.Number, "sqlstate", string(mysqlError.SQLState[:]))
	}
	return attrs
}

type statusWriter struct {
	http.ResponseWriter
	status    int
	requestID string
}

func (writer *statusWriter) WriteHeader(status int) {
	if writer.status != 0 {
		return
	}
	writer.status = status
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *statusWriter) Write(data []byte) (int, error) {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	return writer.ResponseWriter.Write(data)
}

func (writer *statusWriter) Flush() {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	if flusher, ok := writer.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (writer *statusWriter) Unwrap() http.ResponseWriter { return writer.ResponseWriter }

// RequestIDFromWriter returns the identifier installed by HTTP middleware.
func RequestIDFromWriter(w http.ResponseWriter) string {
	withID, _ := w.(interface{ LoggingRequestID() string })
	if withID == nil {
		return ""
	}
	return withID.LoggingRequestID()
}

func (writer *statusWriter) LoggingRequestID() string { return writer.requestID }

// HTTP adds an internal request identifier to context and logs server errors
// with a sanitized path. Query strings, request bodies, and remote addresses
// are intentionally omitted.
func HTTP(next http.Handler, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := newRequestID()
		ctx := WithRequestID(r.Context(), requestID)
		started := time.Now()
		response := &statusWriter{ResponseWriter: w, requestID: requestID}
		defer func() {
			if recovered := recover(); recovered != nil {
				logger.ErrorContext(ctx, "http.panic", "event", "http.panic", "request_id", requestID,
					"method", r.Method, "path", r.URL.Path, "panic_type", reflect.TypeOf(recovered).String())
				panic(recovered)
			}
			if response.status >= http.StatusInternalServerError {
				logger.ErrorContext(ctx, "http.server_error", "event", "http.server_error", "request_id", requestID,
					"method", r.Method, "path", r.URL.Path, "status", response.status,
					"duration_ms", float64(time.Since(started))/float64(time.Millisecond))
			}
		}()
		next.ServeHTTP(response, r.WithContext(ctx))
	})
}

func newRequestID() string {
	return "http_" + cryptorand.Text()
}
