package db

import (
	"context"
	"log"
	"os"
	"strings"
	"time"

	"gorm.io/gorm/logger"
)

// What people typed stays out of the log, also with database.debug: statements are
// printed with "?" for their values and errors without what they quote.

// Scan logs its statement through a recorder that does not know ParameterizedQueries.
// gorm has this one filter for the whole process.
func init() {
	logger.RecorderParamsFilter = func(_ context.Context, sql string, _ ...any) (string, []any) { return sql, nil }
}

// newLogger is gorm's default logger without the values, and without an error for a
// lookup that found nothing: that is an answer, which the caller gets.
func newLogger() logger.Interface {
	return logger.New(logWriter{log.New(os.Stdout, "\r\n", log.LstdFlags)}, logger.Config{
		SlowThreshold:             200 * time.Millisecond,
		LogLevel:                  logger.Warn,
		Colorful:                  true,
		ParameterizedQueries:      true,
		IgnoreRecordNotFoundError: true,
	})
}

type logWriter struct{ *log.Logger }

// Printf cuts what an error quotes: "Incorrect integer value: '?' for column ..." from
// the database, a value that Scan cannot convert from database/sql. A quote inside a
// value is not escaped in these texts, so everything between the first and the last
// one goes.
func (w logWriter) Printf(format string, args ...any) {
	for i, a := range args {
		err, ok := a.(error)
		if !ok {
			continue
		}
		s := err.Error()
		if from, to := strings.IndexAny(s, `'"`), strings.LastIndexAny(s, `'"`); from < to {
			s = s[:from] + "'?'" + s[to+1:]
		}
		args[i] = s
	}
	w.Logger.Printf(format, args...)
}
