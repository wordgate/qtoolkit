package log

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
)

// maxBody is the size up to which a body is logged, and held in memory for it.
const maxBody = 64 << 10

// MiddlewareRequestLog logs a line for each request when it is answered: at error level for a status from 500, at
// warning from 400, else at info. logResponseContent adds the body of a JSON answer.
//
// The value of a key that names a secret (see secretKeys) is logged as ***. Over 64 KB, a body, the query, a path
// parameter or the location is replaced by its size, and so is a body that is not what its content type says.
func MiddlewareRequestLog(logResponseContent bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		RequestId(c)

		params := map[string]any{}
		for _, p := range c.Params {
			params[p.Key] = maskValue(p.Key, p.Value)
		}
		request := map[string]any{
			"path":   c.FullPath(),
			"method": c.Request.Method,
			"params": params,
		}
		if c.Request.Method != http.MethodGet {
			request["contentType"] = c.ContentType()
			request["body"] = requestBody(c)
		}

		w := &responseLog{ResponseWriter: c.Writer}
		if logResponseContent {
			c.Writer = w
		}

		c.Next()

		status := c.Writer.Status()
		contentType, _, _ := strings.Cut(c.Writer.Header().Get("Content-Type"), ";")
		response := map[string]any{
			"contentType": contentType,
			"status":      status,
			"size":        c.Writer.Size(),
			"body":        "-",
		}
		if logResponseContent && strings.Contains(contentType, "json") {
			response["body"] = w.text()
		}
		if status >= 300 && status < 400 {
			response["location"] = maskText(c.Writer.Header().Get("Location"), 0)
		}

		entry := WithFields(c, map[string]any{"request": request, "response": response})
		switch {
		case status >= 500:
			entry.Error()
		case status >= 400:
			entry.Warn()
		default:
			entry.Info()
		}
	}
}

func omitted(size any) string { return fmt.Sprintf("<%v bytes omitted>", size) }

// requestBody returns what to log of the body. The handler still gets all of it, and an error of reading it.
func requestBody(c *gin.Context) any {
	r := c.Request
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
	default:
		return map[string]any{}
	}
	if r.ContentLength > maxBody {
		return omitted(r.ContentLength)
	}

	// Another type is not read: its body is not logged.
	isJSON := c.ContentType() == "application/json"
	var body []byte
	if r.Body != nil && (isJSON || c.ContentType() == "application/x-www-form-urlencoded") {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		rest := io.Reader(r.Body)
		if err != nil {
			rest = failed{err}
		}
		r.Body = replayed{io.MultiReader(bytes.NewReader(body), rest), r.Body}
		if len(body) > maxBody {
			return omitted(fmt.Sprintf("more than %d", maxBody))
		}
		if err != nil {
			return omitted(len(body))
		}
	}

	if !isJSON {
		return formFields(string(body), r.URL.RawQuery)
	}
	fields := map[string]any{}
	if len(body) == 0 {
		return fields
	}
	masked, ok := maskJSON(body, 0)
	if !ok || json.Unmarshal(masked, &fields) != nil {
		return omitted(len(body))
	}
	return fields
}

// formFields returns the fields of a form and of the query, as the handler finds them in Request.Form. It does not call
// ParseForm: the handler's own call must see an error of reading the body.
func formFields(body, query string) any {
	fields := map[string]any{}
	for _, encoded := range []string{body, query} {
		if len(encoded) > maxBody {
			return omitted(len(encoded))
		}
		values, err := url.ParseQuery(encoded)
		if err != nil {
			return omitted(len(encoded))
		}
		for key, vs := range values {
			// JSON, XML or a URL sent as a form: its text, with the secrets, has become a key.
			if strings.ContainsAny(key, "{}<>=%\"\n") {
				return omitted(len(encoded))
			}
			if isSecret(key) {
				fields[key] = "***"
				continue
			}
			list, _ := fields[key].([]string)
			for _, v := range vs {
				list = append(list, maskText(v, 0))
			}
			fields[key] = list
		}
	}
	return fields
}

// replayed is a request body of which a part was read already.
type replayed struct {
	io.Reader
	io.Closer
}

type failed struct{ err error }

func (f failed) Read([]byte) (int, error) { return 0, f.err }

// responseLog keeps a JSON answer of up to maxBody bytes.
type responseLog struct {
	gin.ResponseWriter
	body []byte
	size int
}

func (w *responseLog) Write(p []byte) (int, error) {
	w.keep(p)
	return w.ResponseWriter.Write(p)
}

func (w *responseLog) WriteString(s string) (int, error) {
	w.keep([]byte(s))
	return w.ResponseWriter.WriteString(s)
}

// Unwrap lets http.ResponseController set a deadline.
func (w *responseLog) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseLog) keep(p []byte) {
	w.size += len(p)
	if w.size > maxBody {
		w.body = nil
	} else if strings.Contains(w.Header().Get("Content-Type"), "json") {
		w.body = append(w.body, p...)
	}
}

func (w *responseLog) text() string {
	if w.size == 0 {
		return ""
	}
	masked, ok := maskJSON(w.body, 0)
	if !ok {
		return omitted(w.size)
	}
	return string(masked)
}
