package log

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	formType = "application/x-www-form-urlencoded"
	leaked   = "S3CR3T" // part of every value that must not be logged
)

// exchange sends one request through the middleware and returns the logged request and response.
func exchange(t *testing.T, req *http.Request, handler gin.HandlerFunc) (request, response map[string]any) {
	t.Helper()
	file := configure(t, "info", false)
	r := gin.New()
	r.Use(MiddlewareRequestLog(true))
	r.Any("/u/:id", handler)
	r.Any("/reset/:reset_token/*rest", handler)
	r.ServeHTTP(httptest.NewRecorder(), req)
	line := readLines(t, file, 1)[0]
	if strings.Contains(line, leaked) {
		t.Errorf("a secret is in the log: %s", line)
	}
	m := parse(t, line)
	return m["request"].(map[string]any), m["response"].(map[string]any)
}

func post(target, contentType, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	return req
}

func TestRequestBody_Masked(t *testing.T) {
	const multipart = "multipart/form-data; boundary=B"
	for name, tc := range map[string]struct {
		target, contentType, body string
		want                      any
	}{
		"every key of the design": {"/u/7", "application/json",
			`{"password":"S3CR3T","old_passwd":"S3CR3T","webhookSecret":"S3CR3T","ACCESS-TOKEN":"S3CR3T","Authorization":"S3CR3T",
			"access_key":"S3CR3T","api-key":"S3CR3T","credentials":"S3CR3T","Private_Key":"S3CR3T","name":"n"}`,
			map[string]any{"password": "***", "old_passwd": "***", "webhookSecret": "***", "ACCESS-TOKEN": "***", "Authorization": "***",
				"access_key": "***", "api-key": "***", "credentials": "***", "Private_Key": "***", "name": "n"}},
		"any depth, any type": {"/u/7", "application/json",
			`{"a":{"b":[1,[{"token" : {"x":"S3CR3T"} , "c":2}],{"secret":["S3CR3T"]}]},"apiKey":123,"password":null}`,
			map[string]any{"a": map[string]any{"b": []any{1.0, []any{map[string]any{"token": "***", "c": 2.0}}, map[string]any{"secret": "***"}}},
				"apiKey": "***", "password": "***"}},
		"escaped key":      {"/u/7", "application/json", `{"\u0074oken":"S3CR3T"}`, map[string]any{"token": "***"}},
		"JSON in a string": {"/u/7", "application/json", `{"data":"{\"token\":\"S3CR3T\",\"a\":1}"}`, map[string]any{"data": `{"token":"***","a":1}`}},
		"text in a string": {"/u/7", "application/json", `{"data":"[urgent] {help}"}`, map[string]any{"data": "[urgent] {help}"}},
		"cut JSON in a string": {"/u/7", "application/json", `{"data":"{\"token\":\"S3CR3T"}`,
			map[string]any{"data": "<16 bytes omitted>"}},
		"cut JSON, escaped key": {"/u/7", "application/json", `{"data":"{\"\\u0074oken\":\"S3CR3T"}`,
			map[string]any{"data": "<21 bytes omitted>"}},
		"URL in a string": {"/u/7", "application/json", `{"url":"https://x.com/a?n=1&access_token=S3CR3T#id_token=S3CR3T"}`,
			map[string]any{"url": "https://x.com/a?n=1&access_token=***"}},
		"broken JSON":         {"/u/7", "application/json", `{"token":"S3CR3T",`, "<18 bytes omitted>"},
		"two JSON values":     {"/u/7", "application/json", `{"a":1}{"token":"S3CR3T"}`, "<25 bytes omitted>"},
		"JSON, not an object": {"/u/7", "application/json", `[{"token":"S3CR3T"}]`, "<20 bytes omitted>"},
		"form and query": {"/u/7?api_key=S3CR3T&q=1", formType, `user[password]=S3CR3T&password=S3CR3T&a=1`,
			map[string]any{"api_key": "***", "q": []any{"1"}, "user[password]": "***", "password": "***", "a": []any{"1"}}},
		"JSON in a form value":    {"/u/7", formType, `data=%7B%22token%22%3A%22S3CR3T%22%7D`, map[string]any{"data": []any{`{"token":"***"}`}}},
		"JSON sent as a form":     {"/u/7", formType, `{"access_key":"a&b=S3CR3T"}`, "<27 bytes omitted>"},
		"URL sent as a form":      {"/u/7", formType, `https%3A%2F%2Fx.com%2F%3Ftoken%3DS3CR3T`, "<39 bytes omitted>"},
		"query that is not valid": {"/u/7?a=%zz", formType, `b=1`, "<5 bytes omitted>"},
		"XML sent as a form":      {"/u/7", formType, `<token>S3CR3T</token>`, "<21 bytes omitted>"},
		"form that is not valid":  {"/u/7", formType, `a=%zz&token=S3CR3T`, "<18 bytes omitted>"},
		"JSON in multipart": {"/u/7?token=S3CR3T", multipart,
			"--B\r\nContent-Disposition: form-data; name=\"meta\"\r\nContent-Type: application/json\r\n\r\n{\"token\":\"S3CR3T\"}\r\n--B--\r\n",
			map[string]any{"token": "***"}},
		"JSON of another type": {"/u/7", "application/vnd.api+json", `{"token":"S3CR3T"}`, map[string]any{}},
	} {
		t.Run(name, func(t *testing.T) {
			var received []byte
			request, _ := exchange(t, post(tc.target, tc.contentType, tc.body), func(c *gin.Context) {
				received, _ = io.ReadAll(c.Request.Body)
			})
			if !reflect.DeepEqual(request["body"], tc.want) {
				t.Errorf("logged %v, want %v", request["body"], tc.want)
			}
			if string(received) != tc.body {
				t.Errorf("the handler got %q", received)
			}
		})
	}
}

// nestJSON puts s into JSON in a string in JSON, n times.
func nestJSON(s string, n int) string {
	for range n {
		quoted, _ := json.Marshal(s)
		s = `{"a":` + string(quoted) + `}`
	}
	return s
}

// Any client can send text that nests as deep as 64 KB allow. Each level read again cost seconds, and a stack frame.
func TestNesting_TakesNoTime(t *testing.T) {
	const limit = 64 << 10
	chain := func(n int) string { return strings.Repeat("a=", (n-len("token=S3CR3T"))/2) + "token=S3CR3T" }
	small, big := 0, limit
	for big-small > 1 {
		if n := (small + big) / 2; len(nestJSON(chain(n), 8)) <= limit {
			small = n
		} else {
			big = n
		}
	}
	escaped := "token=S3CR3T"
	for len(escaped) < limit-1000 {
		escaped = "a=" + url.QueryEscape(escaped)
	}
	for name, req := range map[string]*http.Request{
		"JSON value":            post("/u/7", "application/json", `{"a":"`+chain(limit-8)+`"}`),
		"form value":            post("/u/7", formType, chain(limit)),
		"query":                 post("/u/7?"+chain(limit), formType, ""),
		"path parameter":        httptest.NewRequest(http.MethodGet, "/u/"+chain(limit), nil),
		"JSON in strings":       post("/u/7", "application/json", nestJSON(chain(small), 8)),
		"JSON in a form value":  post("/u/7", formType, "a="+url.QueryEscape(nestJSON(chain(small/3), 8))),
		"escaped again":         post("/u/7", formType, escaped),
		"escaped percent":       post("/u/7", "application/json", `{"a":"b=%`+strings.Repeat("25", limit/2-8)+`"}`),
		"many small parameters": post("/u/7", "application/json", `{"a":"`+strings.Repeat("a=b&", limit/4-2)+`"}`),
		"deep arrays":           post("/u/7", "application/json", `{"a":`+strings.Repeat("[", 9000)+strings.Repeat("]", 9000)+`}`),
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			exchange(t, req, func(c *gin.Context) {})
			if took := time.Since(start); took > time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
}

// However deep a secret is, and however its key is escaped, it is masked or the text around it is omitted.
func TestNesting_HidesSecrets(t *testing.T) {
	for n := range 10 {
		escaped, mixed := "%74oken=S3CR3T", `{"\u0074oken":"S3CR3T"}`
		for range n {
			escaped = "a=" + url.QueryEscape(escaped)
			mixed = nestJSON("a="+url.QueryEscape(mixed), 1)
		}
		for name, text := range map[string]string{
			"chain":           strings.Repeat("a=", n) + "%74oken=S3CR3T",
			"escaped":         escaped,
			"JSON":            nestJSON(`{"\u0074oken":"S3CR3T"}`, n),
			"JSON and escape": mixed,
		} {
			t.Run(fmt.Sprintf("%s %d", name, n), func(t *testing.T) {
				body, _ := json.Marshal(map[string]string{"text": text})
				exchange(t, post("/u/7", "application/json", string(body)), func(c *gin.Context) {
					c.Data(200, "application/json", body)
				})
			})
		}
	}
}

// A value may be unescaped more than once: what was %20, %26 or %23 in it does not end the secret.
func TestSecretWithSeparators_Hidden(t *testing.T) {
	for _, text := range []string{
		"a=token%3Dabc%20S3CR3T", "a=token%3Dabc%26S3CR3T", "a=token%3Dabc%23S3CR3T", "token%3Dabc%20S3CR3T",
		"/l?next=%2Fx%3Ftoken%3Dabc%2520S3CR3T%2526S3CR3T%2523S3CR3T&b=1", "/l?next=/x?token=abc%20S3CR3T%26S3CR3T",
		"password=two S3CR3T", "password = S3CR3T", "a=1&password=x&S3CR3T#S3CR3T", "x%3Ftoken%3DS3CR3T=1",
		`a={"b":"c&d", "token":"S3CR3T"}`, `a={"token": "x S3CR3T"}`,
		`"{\"token\":\"S3CR3T\"}"`, `answer: {"token":"S3CR3T"}`, `answer: {"b":"c&d","token":"S3CR3T"}`, "a=100%&%74oken=S3CR3T", "a=100%25%26%2574oken%3DS3CR3T",
	} {
		body, _ := json.Marshal(map[string]string{"text": text})
		escaped := url.QueryEscape(text)
		for name, req := range map[string]*http.Request{
			"JSON value":     post("/u/7", "application/json", string(body)),
			"form value":     post("/u/7", formType, "text="+escaped),
			"form":           post("/u/7", formType, text),
			"query":          post("/u/7?text="+escaped, formType, ""),
			"path parameter": httptest.NewRequest(http.MethodGet, "/u/"+url.PathEscape(strings.ReplaceAll(text, "/", ".")), nil),
			"location":       httptest.NewRequest(http.MethodGet, "/u/7", nil),
		} {
			if name == "form" && !strings.HasPrefix(text, "a=token") {
				continue // S3CR3T is a field of its own there
			}
			t.Run(name+" "+text, func(t *testing.T) {
				exchange(t, req, func(c *gin.Context) {
					if name == "location" {
						c.Header("Location", text)
						c.Status(http.StatusFound)
					}
				})
			})
		}
	}
}

// Words that only look like a secret's name stay readable.
func TestHarmlessText_Logged(t *testing.T) {
	for _, text := range []string{"reset your password", "/reset-password?lang=de&n=1#top", "50% off: a=b", "a b&c=d%20e", "x==", "[50%] {a=b}"} {
		body, _ := json.Marshal(map[string]string{"text": text})
		request, _ := exchange(t, post("/u/7", "application/json", string(body)), func(c *gin.Context) {})
		if got := request["body"].(map[string]any)["text"]; got != text {
			t.Errorf("%q is logged as %q", text, got)
		}
	}
}

func TestLongParameters_Omitted(t *testing.T) {
	const size = 64<<10 + 1
	long := strings.Repeat("x", size)
	request, response := exchange(t, post("/u/"+long+"?"+long, formType, "a=1"), func(c *gin.Context) {
		c.Redirect(http.StatusFound, "/"+long[1:])
	})
	want := "<65537 bytes omitted>"
	if got := request["params"].(map[string]any)["id"]; got != want {
		t.Errorf("path parameter: %.99v", got)
	}
	if got := request["body"]; got != want {
		t.Errorf("query: %.99v", got)
	}
	if got := response["location"]; got != want {
		t.Errorf("location: %.99v", got)
	}
}

func TestPathParameters_Masked(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/reset/S3CR3T/a", nil)
	request, _ := exchange(t, req, func(c *gin.Context) {})
	if want := map[string]any{"reset_token": "***", "rest": "/a"}; !reflect.DeepEqual(request["params"], want) {
		t.Errorf("params %v", request["params"])
	}
}

func TestResponse_Masked(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		// Everything but the secret stays as it was sent: order, spaces, long numbers.
		"new token":      {`{"z":0, "data": {"token" : "S3CR3T" , "id":12345678901234567890}}`, `{"z":0, "data": {"token" : "***" , "id":12345678901234567890}}`},
		"key sent twice": {`{"data":{"token":"S3CR3T"},"data":1}`, `{"data":{"token":"***"},"data":1}`},
		"array":          {`[{"secret":1},{"secret":"S3CR3T"}]`, `[{"secret":"***"},{"secret":"***"}]`},
		"lines of JSON":  {"{\"a\":1}\n{\"token\":\"S3CR3T\"}\n", "<27 bytes omitted>"},
		"broken":         {`{"token":"S3CR3T`, "<16 bytes omitted>"},
	} {
		t.Run(name, func(t *testing.T) {
			_, response := exchange(t, httptest.NewRequest(http.MethodGet, "/u/7", nil), func(c *gin.Context) {
				c.Header("Content-Type", "application/json")
				c.Writer.WriteString(tc.body[:5])
				c.Writer.Write([]byte(tc.body[5:]))
			})
			if response["body"] != tc.want {
				t.Errorf("logged %v, want %v", response["body"], tc.want)
			}
		})
	}
}

func TestLocation_Masked(t *testing.T) {
	for location, want := range map[string]string{
		"https://x.com/cb?state=1&access_token=S3CR3T": "https://x.com/cb?state=1&access_token=***",
		"/cb#id%5Ftoken=S3CR3T":                        "/cb#***",
		"/login?next=https://x.com/a?token=S3CR3T":     "/login?next=https://x.com/a?token=***",
		"/login?next=%2Fa%3Ftoken%3DS3CR3T%26b%3D1":    "/login?next=***",
	} {
		_, response := exchange(t, httptest.NewRequest(http.MethodGet, "/u/7", nil), func(c *gin.Context) {
			c.Redirect(http.StatusFound, location)
		})
		if response["location"] != want {
			t.Errorf("logged %v, want %v", response["location"], want)
		}
	}
}

func TestBodySize(t *testing.T) {
	const limit = 64 << 10
	wrap := func(n int) string { return `{"a":"` + strings.Repeat("x", n-8) + `"}` }
	echo := func(c *gin.Context) {
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			t.Error(err)
		}
		c.Data(200, "application/json", body)
	}
	for _, tc := range []struct {
		n       int
		chunked bool
		request string
	}{
		{limit, false, ""},
		{limit, true, ""},
		{limit + 1, false, "<65537 bytes omitted>"},
		{limit + 1, true, "<more than 65536 bytes omitted>"},
	} {
		req := post("/u/7", "application/json", wrap(tc.n))
		if tc.chunked {
			req.ContentLength = -1
		}
		request, response := exchange(t, req, echo)
		if tc.request == "" {
			if len(request["body"].(map[string]any)["a"].(string)) != tc.n-8 || len(response["body"].(string)) != tc.n {
				t.Errorf("%d bytes are not logged whole", tc.n)
			}
			continue
		}
		if request["body"] != tc.request || response["body"] != "<65537 bytes omitted>" || response["size"] != float64(tc.n) {
			t.Errorf("chunked %v: request %.99v, response %.99v", tc.chunked, request["body"], response["body"])
		}
	}
}

type repeat struct{ left int }

func (r *repeat) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.left)
	r.left -= n
	return n, nil
}

func TestLargeBodies_NotInMemory(t *testing.T) {
	const size = 64 << 20
	for _, contentType := range []string{"application/json", formType, "multipart/form-data; boundary=B", "application/octet-stream"} {
		for _, length := range []int64{size, -1} {
			req := httptest.NewRequest(http.MethodPost, "/u/7", &repeat{size})
			req.ContentLength = length
			req.Header.Set("Content-Type", contentType)
			file := configure(t, "info", false)
			r := gin.New()
			var got int64
			r.POST("/u/:id", MiddlewareRequestLog(true), func(c *gin.Context) {
				got, _ = io.Copy(io.Discard, c.Request.Body)
				c.Header("Content-Type", "application/json")
				chunk := make([]byte, 32<<10)
				for range size / len(chunk) {
					c.Writer.Write(chunk)
				}
			})
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			r.ServeHTTP(discard{http.Header{}}, req)
			runtime.ReadMemStats(&after)
			if used := after.TotalAlloc - before.TotalAlloc; used > 2<<20 {
				t.Errorf("%s, length %d: allocated %d MB", contentType, length, used>>20)
			}
			if got != size {
				t.Errorf("the handler got %d bytes", got)
			}
			if line := readLines(t, file, 1)[0]; len(line) > 1000 {
				t.Errorf("a line of %d bytes", len(line))
			}
		}
	}
}

type discard struct{ header http.Header }

func (d discard) Header() http.Header         { return d.header }
func (d discard) Write(p []byte) (int, error) { return len(p), nil }
func (d discard) WriteHeader(int)             {}

func TestBodyReadError_ReachesHandler(t *testing.T) {
	cut := errors.New("connection lost")
	for _, contentType := range []string{formType, "application/json"} {
		req := post("/u/7", contentType, "")
		req.Body = io.NopCloser(io.MultiReader(strings.NewReader("a=1&token=S3CR"), &errReader{cut}))
		req.ContentLength = 100
		var parseErr error
		var received string
		request, _ := exchange(t, req, func(c *gin.Context) {
			if contentType == formType {
				parseErr = c.Request.ParseForm()
				return
			}
			var body []byte
			body, parseErr = io.ReadAll(c.Request.Body)
			received = string(body)
		})
		if !errors.Is(parseErr, cut) {
			t.Errorf("%s: the handler got error %v", contentType, parseErr)
		}
		if contentType != formType && received != "a=1&token=S3CR" {
			t.Errorf("the handler got %q", received)
		}
		if request["body"] != "<14 bytes omitted>" {
			t.Errorf("logged %v", request["body"])
		}
	}
}

func TestBodyMissing(t *testing.T) {
	req := post("/u/7", "application/json", "")
	req.Body = nil // as http.NewRequest leaves it, in the tests of a service
	request, _ := exchange(t, req, func(c *gin.Context) {})
	if !reflect.DeepEqual(request["body"], map[string]any{}) {
		t.Errorf("logged %v", request["body"])
	}
}

// The answer arrives piece by piece, before the handler returns, and the handler can still set a deadline.
func TestStreaming(t *testing.T) {
	configure(t, "info", false)
	release := make(chan struct{})
	r := gin.New()
	r.GET("/", MiddlewareRequestLog(true), func(c *gin.Context) {
		if err := http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Error(err)
		}
		c.Header("Content-Type", "application/json")
		c.Writer.WriteString("first\n")
		c.Writer.Flush()
		<-release
		c.Writer.WriteString("second\n")
	})
	server := httptest.NewServer(r)
	defer server.Close()
	res, err := (&http.Client{Timeout: 10 * time.Second}).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	lines := bufio.NewReader(res.Body)
	first, err := lines.ReadString('\n')
	close(release)
	second, _ := lines.ReadString('\n')
	if first != "first\n" || err != nil || second != "second\n" {
		t.Errorf("got %q (%v), %q", first, err, second)
	}
}

func TestHijack(t *testing.T) {
	file := configure(t, "info", false)
	r := gin.New()
	r.GET("/", MiddlewareRequestLog(true), func(c *gin.Context) {
		conn, _, err := c.Writer.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 3\r\nConnection: close\r\n\r\nraw")
	})
	server := httptest.NewServer(r)
	defer server.Close()
	res, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if body, _ := io.ReadAll(res.Body); string(body) != "raw" {
		t.Errorf("got %q", body)
	}
	readLines(t, file, 1)
}

type key struct{}

func TestRequestId_DerivedContext(t *testing.T) {
	c := ginContext("req-1")
	timed, cancel := context.WithTimeout(context.WithValue(c, key{}, 1), time.Minute)
	defer cancel()
	for name, ctx := range map[string]context.Context{"derived": timed, "without cancel": context.WithoutCancel(c), "itself": c} {
		if id := RequestId(ctx); id != "req-1" {
			t.Errorf("%s: %q", name, id)
		}
	}
	var none *gin.Context
	for name, ctx := range map[string]context.Context{"nil": nil, "nil gin context": none, "plain": context.Background()} {
		if id := RequestId(ctx); id != "background" {
			t.Errorf("%s: %q", name, id)
		}
	}
	fresh, _ := gin.CreateTestContext(httptest.NewRecorder())
	if id := RequestId(context.WithoutCancel(fresh)); id == "background" || id != RequestId(fresh) {
		t.Errorf("a derived context got %q, the request %q", id, RequestId(fresh))
	}
}

// errReader reports its error once, then the end: a reader need not repeat an error.
type errReader struct{ err error }

func (r *errReader) Read([]byte) (int, error) {
	err := r.err
	r.err = io.EOF
	return 0, err
}

// Decoded, the masked text must be the decoded text with its secrets masked; bytes may change only where a value did.
func FuzzMaskJSON(f *testing.F) {
	for _, s := range []string{
		`{"token":"x"}`, `[1,{"a":{"secret":[1]}} , "b"]`, ` {"a" : -1.5e3 , "password" : true } `, `{"a":"b","a":{"token" :1},"":[]}`,
		`"a=1&token=2"`, `{"secret":1,"x":{"api_key":{"y":[{}]}},"z":"\ud800"}`, `1`, `[[],{},[{}]]`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var v any
		valid := json.Unmarshal(data, &v) == nil
		masked, ok := maskJSON(data, 0)
		if !json.Valid(data) {
			if ok {
				t.Fatalf("%q is not JSON", data)
			}
			return
		}
		if !valid {
			return // a number too large for float64
		}
		var got any
		if err := json.Unmarshal(masked, &got); err != nil {
			t.Fatalf("%q became %q: %v", data, masked, err)
		}
		if want := maskDecoded(v); !reflect.DeepEqual(got, want) {
			t.Fatalf("%q became %q", data, masked)
		}
		if reflect.DeepEqual(v, got) && !strings.Contains(string(masked), "***") && string(masked) != string(data) {
			t.Fatalf("%q changed to %q", data, masked)
		}
	})
}

func maskDecoded(v any) any {
	switch v := v.(type) {
	case string:
		return maskText(v, 1)
	case []any:
		for i := range v {
			v[i] = maskDecoded(v[i])
		}
	case map[string]any:
		for key := range v {
			if isSecret(key) {
				v[key] = "***"
			} else {
				v[key] = maskDecoded(v[key])
			}
		}
	}
	return v
}
