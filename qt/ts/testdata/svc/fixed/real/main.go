// Command real calls every route of package fixed and prints what gin and
// encoding/json make of it: name -> method, path, body and the data answered.
package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"

	"example.com/svc/fixed"
	"github.com/gin-gonic/gin"
)

var bodies = map[string]string{
	"body": `{"id":"7","title":"t","phone-number":"1","pin":[1,2]}`,
}

type call struct {
	Method, Path string
	Status       int
	Body, Data   json.RawMessage
}

func main() {
	gin.SetMode(gin.ReleaseMode)
	r, calls := fixed.New(), map[string]call{}
	for _, ri := range r.Routes() {
		name := ri.Handler[strings.LastIndex(ri.Handler, ".")+1:]
		w := httptest.NewRecorder()
		req := httptest.NewRequest(ri.Method, ri.Path, strings.NewReader(bodies[name]))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		c := call{Method: ri.Method, Path: ri.Path, Status: w.Code}
		if b := bodies[name]; b != "" {
			c.Body = json.RawMessage(b)
		}
		var answer struct{ Data json.RawMessage }
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
				panic(err)
			}
		}
		c.Data = answer.Data
		calls[name] = c
	}
	if err := json.NewEncoder(os.Stdout).Encode(calls); err != nil {
		panic(err)
	}
}
