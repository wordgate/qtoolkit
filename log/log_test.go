package log

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
)

var stamp = regexp.MustCompile(`"time":"[^"]*"`)

// The exact text of a line: the time, the level and the message come first, the caller's fields in alphabetical order.
func TestLine(t *testing.T) {
	configure(t, "info", false)
	var buf bytes.Buffer
	SetOutput(&buf)
	Warnf(context.Background(), "a<b & c")
	WithFields(ginContext("req-1"), map[string]any{"z": "<&>", "a": 1, "level": "mine", "msg": 2, "time": "now",
		"at": time.Date(2026, 1, 2, 3, 4, 5, 6000, time.UTC)}).Info("x")
	want := `{"time":"","level":"warning","msg":"a<b & c","reqId":"background"}
{"time":"","level":"info","msg":"x","reqId":"req-1","a":1,"at":"2026-01-02T03:04:05.000006Z","level":"mine","msg":2,"time":"","z":"<&>"}
`
	if got := stamp.ReplaceAllString(buf.String(), `"time":""`); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestWithField_LeavesTheEntry(t *testing.T) {
	file := configure(t, "info", false)
	mine := map[string]any{"a": 1}
	entry := WithFields(context.Background(), mine)
	entry.WithField("b", 2)
	entry.Info()
	expect(t, file, `{"level":"info","msg":"","reqId":"background","a":1}`)
	if len(mine) != 1 {
		t.Errorf("the caller's map became %v", mine)
	}
}

func TestSetOutput(t *testing.T) {
	file := configure(t, "info", true)
	var buf bytes.Buffer
	SetOutput(&buf) // before the first line
	Infof(context.Background(), "one")
	gin.DefaultWriter.Write([]byte("two\n"))
	gin.DefaultErrorWriter.Write([]byte("three\n"))
	if n := strings.Count(buf.String(), "\n"); n != 3 {
		t.Errorf("got %d lines:\n%s", n, &buf)
	}
	if data, _ := os.ReadFile(file); len(data) > 0 {
		t.Errorf("the file got %s", data)
	}

	var all sync.WaitGroup
	for range 4 {
		all.Go(func() { Infof(context.Background(), "x") })
		all.Go(func() { SetOutput(io.Discard) })
	}
	all.Wait()
}

func TestFatalLevels_KeepErrors(t *testing.T) {
	for _, level := range []string{"fatal", "panic"} {
		file := configure(t, level, false)
		Warnf(context.Background(), "x")
		Errorf(context.Background(), "x")
		expect(t, file, `{"level":"error","msg":"x","reqId":"background"}`)
	}
}

// capture returns what f writes to *std, os.Stdout or os.Stderr.
func capture(t *testing.T, std **os.File, f func()) string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "std"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	old := *std
	*std = file
	defer func() { *std = old }()
	f()
	data, _ := os.ReadFile(file.Name())
	return string(data)
}

func TestUnwritablePath_LogsToStdout(t *testing.T) {
	configure(t, "info", false)
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(notDir, "app.log"), t.TempDir()} {
		viper.Set("log.path", path)
		initOnce = sync.Once{}
		got := capture(t, &os.Stdout, func() { Infof(context.Background(), "kept") })
		lines := strings.Split(got, "\n")
		if len(lines) != 3 || !strings.Contains(lines[0], `"level":"error"`) || !strings.Contains(lines[0], filepath.Dir(path)) ||
			!strings.Contains(lines[1], `"msg":"kept"`) {
			t.Errorf("stdout got:\n%s", got)
		}
	}
}

func TestLostLine_IsReported(t *testing.T) {
	configure(t, "info", false)
	r, w := io.Pipe()
	r.CloseWithError(errors.New("disk full"))
	SetOutput(w)
	got := capture(t, &os.Stderr, func() { Infof(context.Background(), "x") })
	if got != "log: a line is lost: disk full\n" {
		t.Errorf("stderr got %q", got)
	}
}

func TestFatalf(t *testing.T) {
	if path := os.Getenv("LOG_TEST_FATAL"); path != "" {
		viper.Set("log.path", path)
		viper.Set("log.level", "panic")
		Fatalf(context.Background(), "gone %d", 1)
		return
	}
	file := filepath.Join(t.TempDir(), "app.log")
	cmd := exec.Command(os.Args[0], "-test.run=^TestFatalf$")
	cmd.Env = append(os.Environ(), "LOG_TEST_FATAL="+file)
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("ended with %v", err)
	}
	expect(t, file, `{"level":"fatal","msg":"gone 1","reqId":"background"}`)
}
