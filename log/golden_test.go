package log

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
)

// Saved log searches depend on these lines. They were recorded from the logrus version of this module; only the order
// of the keys is not compared.

// configure makes the next log call read the configuration again. The log goes to the returned file.
func configure(t *testing.T, level string, isDev bool) string {
	t.Helper()
	gin.SetMode(gin.ReleaseMode)
	file := filepath.Join(t.TempDir(), "sub", "app.log")
	viper.Set("log.level", level)
	viper.Set("log.path", file)
	viper.Set("is_dev", isDev)
	initOnce = sync.Once{}
	t.Cleanup(func() {
		viper.Reset()
		initOnce = sync.Once{}
	})
	return file
}

// readLines waits until the file has n lines and returns them.
func readLines(t *testing.T, file string, n int) []string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		data, _ := os.ReadFile(file)
		lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
		if len(data) > 0 && len(lines) >= n {
			if len(lines) > n {
				t.Fatalf("got %d lines, want %d:\n%s", len(lines), n, data)
			}
			return lines
		}
		if time.Now().After(deadline) {
			t.Fatalf("want %d lines, got:\n%s", n, data)
		}
	}
}

func parse(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("not JSON: %v: %s", err, line)
	}
	return m
}

// expect compares the lines without their time, which must have the usual format.
func expect(t *testing.T, file string, want ...string) {
	t.Helper()
	for i, line := range readLines(t, file, len(want)) {
		got := parse(t, line)
		stamp, _ := got["time"].(string)
		at, err := time.ParseInLocation("2006-01-02 15:04:05.000", stamp, time.Local)
		if err != nil || time.Since(at).Abs() > time.Minute || len(stamp) != 23 {
			t.Errorf("line %d: time %q: %v", i, stamp, err)
		}
		delete(got, "time")
		if !reflect.DeepEqual(got, parse(t, want[i])) {
			t.Errorf("line %d\n got %s\nwant %s", i, line, want[i])
		}
	}
}

func ginContext(id string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set(CTX_REQUEST_ID, id)
	return c
}

func TestGolden_Levels(t *testing.T) {
	file := configure(t, "trace", false)
	ctx := context.Background()
	Debugf(ctx, "d %d", 1)
	Infof(ctx, "a<b & c > %q", "x")
	Warnf(ginContext("req-1"), "two\nlines\n")
	Errorf(nil, "失败: %v", errors.New("boom"))
	Error(ctx, "response error:", "text", 1, 2, errors.New("boom"))
	expect(t, file,
		`{"level":"debug","msg":"d 1","reqId":"background"}`,
		`{"level":"info","msg":"a<b & c > \"x\"","reqId":"background"}`,
		`{"level":"warning","msg":"two\nlines\n","reqId":"req-1"}`,
		`{"level":"error","msg":"失败: boom","reqId":"background"}`,
		`{"level":"error","msg":"response error:text1 2 boom","reqId":"background"}`,
	)
}

func TestGolden_LevelNames(t *testing.T) {
	for level, want := range map[string]string{
		"trace": "debug info warning error", "debug": "debug info warning error", "DEBUG": "debug info warning error",
		"info": "info warning error", "": "info warning error", "nonsense": "info warning error",
		"warn": "warning error", "warning": "warning error", "error": "error",
	} {
		file := configure(t, level, false)
		ctx := context.Background()
		Debugf(ctx, "x")
		Infof(ctx, "x")
		Warnf(ctx, "x")
		Errorf(ctx, "x")
		var got []string
		for _, line := range readLines(t, file, len(strings.Fields(want))) {
			got = append(got, parse(t, line)["level"].(string))
		}
		if strings.Join(got, " ") != want {
			t.Errorf("log.level %q: got %v, want %s", level, got, want)
		}
	}
}

func TestGolden_WithFields(t *testing.T) {
	file := configure(t, "info", false)
	base := WithFields(ginContext("req-1"), map[string]any{
		"reqId": "overwritten", "err": errors.New("boom"), "wait": time.Second, "n": 1, "none": nil,
		"nested": map[string]any{"html": "<&>"}, "raw": []byte("ab"),
	})
	base.WithField("n", 2).Info("one ", "two")
	base.Warn()
	WithFields(context.Background(), nil).WithField("reqId", "mine").Error("x")
	fields := `"err":"boom","wait":1000000000,"none":null,"nested":{"html":"<&>"},"raw":"YWI="`
	expect(t, file,
		`{"level":"info","msg":"one two","reqId":"req-1","n":2,`+fields+`}`,
		`{"level":"warning","msg":"","reqId":"req-1","n":1,`+fields+`}`,
		`{"level":"error","msg":"x","reqId":"mine"}`,
	)
}

func TestGolden_GinWriters(t *testing.T) {
	file := configure(t, "info", true)
	Infof(context.Background(), "first")
	gin.DefaultWriter.Write([]byte("[GIN] a\r\n\nb\n"))
	readLines(t, file, 4)
	gin.DefaultErrorWriter.Write([]byte("panic\n"))
	expect(t, file,
		`{"level":"info","msg":"first","reqId":"background"}`,
		`{"level":"info","msg":"[GIN] a"}`,
		`{"level":"info","msg":""}`,
		`{"level":"info","msg":"b"}`,
		`{"level":"error","msg":"panic"}`,
	)

	file = configure(t, "info", false)
	Infof(context.Background(), "first")
	gin.DefaultErrorWriter.Write([]byte("panic\n"))
	Infof(context.Background(), "last")
	readLines(t, file, 2)
}

func TestGolden_RequestLine(t *testing.T) {
	form := "application/x-www-form-urlencoded"
	reply := func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) }
	okLine := `"response":{"contentType":"application/json","status":200,"size":11,"body":"{\"ok\":true}"}`
	for name, tc := range map[string]struct {
		method, target, contentType, body string
		handler                           gin.HandlerFunc
		want                              string
	}{
		"json": {"POST", "/u/7?q=1", "application/json; charset=utf-8", `{"a":[1,{"b":null}],"big":12345678901234567890}`, reply,
			`{"level":"info","request":{"path":"/u/:id","method":"POST","params":{"id":"7"},"contentType":"application/json","body":{"a":[1,{"b":null}],"big":12345678901234567000}},` + okLine},
		"json null": {"POST", "/u/7", "application/json", `null`, reply,
			`{"level":"info","request":{"path":"/u/:id","method":"POST","params":{"id":"7"},"contentType":"application/json","body":null},` + okLine},
		"json empty": {"PUT", "/u/7", "application/json", ``, reply,
			`{"level":"info","request":{"path":"/u/:id","method":"PUT","params":{"id":"7"},"contentType":"application/json","body":{}},` + okLine},
		"form and query": {"PATCH", "/u/7?a=3&q=1", form, `a=1&a=2&b=x+y`, reply,
			`{"level":"info","request":{"path":"/u/:id","method":"PATCH","params":{"id":"7"},"contentType":"` + form + `","body":{"a":["1","2","3"],"b":["x y"],"q":["1"]}},` + okLine},
		"other type": {"POST", "/u/7?q=1", "text/plain", `hello`, reply,
			`{"level":"info","request":{"path":"/u/:id","method":"POST","params":{"id":"7"},"contentType":"text/plain","body":{"q":["1"]}},` + okLine},
		"get": {"GET", "/u/7?q=1", "", ``, reply,
			`{"level":"info","request":{"path":"/u/:id","method":"GET","params":{"id":"7"}},` + okLine},
		"delete": {"DELETE", "/u/7?q=1", "application/json", `{"a":1}`, reply,
			`{"level":"info","request":{"path":"/u/:id","method":"DELETE","params":{"id":"7"},"contentType":"application/json","body":{}},` + okLine},
		"no route": {"GET", "/none", "", ``, reply,
			`{"level":"warning","request":{"path":"","method":"GET","params":{}},"response":{"contentType":"","status":404,"size":-1,"body":"-"}`},
		"error, not json": {"GET", "/u/7", "", ``, func(c *gin.Context) { c.String(500, "broken") },
			`{"level":"error","request":{"path":"/u/:id","method":"GET","params":{"id":"7"}},"response":{"contentType":"text/plain","status":500,"size":6,"body":"-"}`},
		"redirect": {"GET", "/u/7", "", ``, func(c *gin.Context) { c.Redirect(302, "/next?a=1&b=2#c") },
			`{"level":"info","request":{"path":"/u/:id","method":"GET","params":{"id":"7"}},"response":{"contentType":"text/html","status":302,"size":42,"body":"-","location":"/next?a=1&b=2#c"}`},
		"json response, verbatim": {"GET", "/u/7", "", ``, func(c *gin.Context) {
			c.Data(200, "application/json", []byte("{\"z\": 12345678901234567890,\n \"a\":\"\\u003c\"}"))
		}, `{"level":"info","request":{"path":"/u/:id","method":"GET","params":{"id":"7"}},"response":{"contentType":"application/json","status":200,"size":42,"body":"{\"z\": 12345678901234567890,\n \"a\":\"\\u003c\"}"}`},
		"json response, empty": {"GET", "/u/7", "", ``, func(c *gin.Context) {
			c.Header("Content-Type", "application/json")
			c.Status(204)
		}, `{"level":"info","request":{"path":"/u/:id","method":"GET","params":{"id":"7"}},"response":{"contentType":"application/json","status":204,"size":-1,"body":""}`},
	} {
		t.Run(name, func(t *testing.T) {
			file := configure(t, "info", false)
			r := gin.New()
			r.Use(func(c *gin.Context) { c.Set(CTX_REQUEST_ID, "req-1") }, MiddlewareRequestLog(true))
			r.Handle(tc.method, "/u/:id", tc.handler)
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			r.ServeHTTP(httptest.NewRecorder(), req)
			expect(t, file, tc.want+`,"msg":"","reqId":"req-1"}`)
		})
	}

	t.Run("response body not wanted", func(t *testing.T) {
		file := configure(t, "info", false)
		r := gin.New()
		r.GET("/", MiddlewareRequestLog(false), reply)
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		line := parse(t, readLines(t, file, 1)[0])
		if body := line["response"].(map[string]any)["body"]; body != "-" {
			t.Errorf("body %v", body)
		}
		if id, _ := line["reqId"].(string); len(id) != 20 {
			t.Errorf("reqId %q", id)
		}
	})
}
