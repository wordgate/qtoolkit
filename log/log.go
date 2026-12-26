// Package log writes JSON lines, each with the id of the request it belongs to.
//
//	log.Infof(ctx, "order %d paid", id)
//	log.WithFields(ctx, map[string]any{"order": id}).Warn("paid twice")
//	router.Use(log.MiddlewareRequestLog(true)) // a line per request, secrets masked
//
// It reads log.level, log.path and is_dev from viper at the first call; see log_config.yml.
package log

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/xid"
	"github.com/spf13/viper"
	"gopkg.in/natefinch/lumberjack.v2"
)

// CTX_REQUEST_ID is the key of the request id in the gin context.
const CTX_REQUEST_ID = "X-Request-ID"

const levelFatal = slog.LevelError + 4

var (
	logger   *slog.Logger
	out      = &output{}
	initOnce sync.Once
)

func getLogger() *slog.Logger {
	initOnce.Do(initialize)
	return logger
}

func initialize() {
	logger = slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{
		Level:       parseLevel(viper.GetString("log.level")),
		ReplaceAttr: formatAttr,
	}))
	out.set(os.Stdout)
	if path := viper.GetString("log.path"); path != "" {
		if err := checkFile(path); err != nil {
			logger.Error(fmt.Sprintf("log: cannot open log.path, logging to stdout: %v", err), "reqId", "background")
		} else {
			out.set(&lumberjack.Logger{Filename: path, MaxSize: 500, MaxBackups: 3, MaxAge: 28})
		}
	}

	gin.DefaultWriter = lineWriter{logger, slog.LevelInfo}
	gin.DefaultErrorWriter = io.Discard
	if viper.GetBool("is_dev") {
		gin.DefaultErrorWriter = lineWriter{logger, slog.LevelError}
	}
}

// checkFile opens the log file once. lumberjack itself opens it at the first line, and renames what it cannot open,
// even a directory.
func checkFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}

// SetOutput sends all further lines, gin's too, to w instead of log.path. It is meant for tests.
func SetOutput(w io.Writer) {
	getLogger()
	out.set(w)
}

// output is the place the lines go to; it can change while others write.
type output struct {
	mu sync.Mutex
	w  io.Writer
}

func (o *output) set(w io.Writer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.w = w
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n, err := o.w.Write(p)
	if err != nil {
		fmt.Fprintf(os.Stderr, "log: a line is lost: %v\n", err) // slog drops the error
	}
	return n, err
}

// lineWriter logs each line written to it.
type lineWriter struct {
	logger *slog.Logger
	level  slog.Level
}

func (w lineWriter) Write(p []byte) (int, error) {
	for line := range strings.Lines(string(p)) {
		w.logger.Log(context.Background(), w.level, strings.TrimRight(line, "\r\n"))
	}
	return len(p), nil
}

func parseLevel(name string) slog.Level {
	switch strings.ToLower(name) {
	case "trace", "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error", "fatal", "panic":
		return slog.LevelError
	}
	return slog.LevelInfo
}

// formatAttr writes the time and the level the way saved log searches expect them. A field of the caller may have the
// same key, so it looks at the type too.
func formatAttr(_ []string, a slog.Attr) slog.Attr {
	switch v := a.Value.Any().(type) {
	case slog.Level:
		if a.Key == slog.LevelKey {
			switch v {
			case slog.LevelWarn:
				return slog.String(a.Key, "warning")
			case levelFatal:
				return slog.String(a.Key, "fatal")
			}
			return slog.String(a.Key, strings.ToLower(v.String()))
		}
	case time.Time:
		if a.Key == slog.TimeKey {
			return slog.String(a.Key, v.Format("2006-01-02 15:04:05.000"))
		}
	}
	return a
}

// RequestId returns the id of the request ctx belongs to, and gives the request one if it has none. ctx is the gin
// context or one derived from it; for any other, c.Request.Context() too, it is "background".
func RequestId(ctx context.Context) string {
	if ctx == nil {
		return "background"
	}
	c, _ := ctx.Value(gin.ContextKey).(*gin.Context)
	if c == nil {
		return "background"
	}
	id := c.GetString(CTX_REQUEST_ID)
	if id == "" {
		id = xid.New().String()
		c.Set(CTX_REQUEST_ID, id)
	}
	return id
}

// Entry is a line in the making: its fields, with the request id among them.
type Entry struct {
	fields map[string]any
}

// WithFields starts a line with the fields and the request id.
func WithFields(ctx context.Context, fields map[string]any) *Entry {
	return (&Entry{fields}).WithField("reqId", RequestId(ctx))
}

// WithField returns a copy of the entry with one more field.
func (e *Entry) WithField(key string, value any) *Entry {
	fields := make(map[string]any, len(e.fields)+1)
	maps.Copy(fields, e.fields)
	fields[key] = value
	return &Entry{fields}
}

func (e *Entry) Info(args ...any)  { e.log(slog.LevelInfo, args) }
func (e *Entry) Warn(args ...any)  { e.log(slog.LevelWarn, args) }
func (e *Entry) Error(args ...any) { e.log(slog.LevelError, args) }

func (e *Entry) log(level slog.Level, args []any) {
	attrs := []slog.Attr{slog.Any("reqId", e.fields["reqId"])}
	for _, key := range slices.Sorted(maps.Keys(e.fields)) {
		if key != "reqId" {
			attrs = append(attrs, slog.Any(key, e.fields[key]))
		}
	}
	getLogger().LogAttrs(context.Background(), level, fmt.Sprint(args...), attrs...)
}

func logf(ctx context.Context, level slog.Level, format string, args []any) {
	if l := getLogger(); l.Enabled(context.Background(), level) {
		l.LogAttrs(context.Background(), level, fmt.Sprintf(format, args...), slog.String("reqId", RequestId(ctx)))
	}
}

func Debugf(ctx context.Context, format string, args ...any) {
	logf(ctx, slog.LevelDebug, format, args)
}

func Infof(ctx context.Context, format string, args ...any) {
	logf(ctx, slog.LevelInfo, format, args)
}

func Warnf(ctx context.Context, format string, args ...any) {
	logf(ctx, slog.LevelWarn, format, args)
}

func Errorf(ctx context.Context, format string, args ...any) {
	logf(ctx, slog.LevelError, format, args)
}

// Error logs its arguments joined as fmt.Sprint does.
func Error(ctx context.Context, args ...any) {
	WithFields(ctx, nil).Error(args...)
}

// Fatalf logs the line and ends the program with exit code 1.
func Fatalf(ctx context.Context, format string, args ...any) {
	logf(ctx, levelFatal, format, args)
	os.Exit(1)
}
