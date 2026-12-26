package ts_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/qt/ts"
)

// The service in testdata/svc is a module of its own, outside the workspace.

func TestWrite(t *testing.T) {
	t.Setenv("GOWORK", "off")
	want, err := os.ReadFile("testdata/svc/want.ts")
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, ts.Write(&out, "testdata/svc", "."))
	assert.Equal(t, string(want), out.String())
}

func TestWrite_Refuses(t *testing.T) {
	t.Setenv("GOWORK", "off")
	for pkg, want := range map[string]string{
		"noanswer":      "bad/noanswer/noanswer.go:7: GET /x: get answers with none of api.OK, api.Answer, api.List",
		"twoanswers":    "bad/twoanswers/twoanswers.go:18: get answers number and string",
		"getbody":       "bad/getbody/getbody.go:10: GET /x binds a body: fetch cannot send one",
		"literal":       "bad/literal/literal.go:10: GET /x: the handler is a function literal: give it a name",
		"samename":      "bad/samename/b/b.go:3: example.com/svc/bad/samename/a.Item and example.com/svc/bad/samename/b.Item are both Item in TypeScript",
		"samecall":      "bad/samecall/samecall.go:11: GET /b: two routes call get",
		"resource":      "bad/resource/resource.go:13: crud resources are not supported yet",
		"path":          "bad/path/path.go:12: GET: the path is not a constant",
		"assignedtwice": "bad/assignedtwice/assignedtwice.go:11: GET: g gets a second router at bad/assignedtwice/assignedtwice.go:12",
		"mountedtwice":  "bad/mountedtwice/mountedtwice.go:16: GET: g gets a second router at bad/mountedtwice/mountedtwice.go:11",
		"fieldtwice":    "bad/fieldtwice/fieldtwice.go:14: GET: g gets a second router at bad/fieldtwice/fieldtwice.go:13",
		"pairtwice":     "bad/pairtwice/pairtwice.go:12: GET: g gets a second router at bad/pairtwice/pairtwice.go:11",
		"routestwice":   "bad/routestwice/routestwice.go:14: GET: g gets a second router at bad/routestwice/routestwice.go:11",
		"ownrouter":     "bad/ownrouter/ownrouter.go:17: GET: g gets a second router at bad/ownrouter/ownrouter.go:14",
		"mapkey":        "bad/mapkey/mapkey.go:16: get: the key is not a constant",
		"page":          "bad/page/page.go:8: qt's own Page and example.com/svc/bad/page.Page are both Page in TypeScript",
		"pagequery":     "bad/pagequery/pagequery.go:8: qt's own PageQuery and example.com/svc/bad/pagequery.pageQuery are both PageQuery in TypeScript",
		"recursive":     "bad/recursive/recursive.go:8: Category holds itself: it cannot be written inline, as a body or a local type",
	} {
		t.Run(pkg, func(t *testing.T) {
			var out bytes.Buffer
			assert.ErrorContains(t, ts.Write(&out, "testdata/svc", "./bad/"+pkg), want)
			assert.Empty(t, out.String())
		})
	}
}

// go list prints only "updates to go.mod needed" and no package: that is an
// error, not an empty file.
func TestWrite_GoModNeedsUpdate(t *testing.T) {
	t.Setenv("GOWORK", "off")
	var out bytes.Buffer
	assert.ErrorContains(t, ts.Write(&out, "testdata/untidy", "."), "no package: run go list . in testdata/untidy")
	assert.Empty(t, out.String())
}

func TestWrite_DoesNotCompile(t *testing.T) {
	t.Setenv("GOWORK", "off")
	assert.ErrorContains(t, ts.Write(&bytes.Buffer{}, "testdata/svc", "./missing"), "missing")
}

// What the generator writes for package fixed agrees with what its server does:
// the paths are gin's, and the types take the JSON that encoding/json reads and writes.
func TestWrite_AsServed(t *testing.T) {
	t.Setenv("GOWORK", "off")
	cmd := exec.Command("go", "run", "./fixed/real")
	cmd.Dir, cmd.Stderr = "testdata/svc", os.Stderr
	b, err := cmd.Output()
	require.NoError(t, err)
	var served map[string]struct {
		Method, Path string
		Status       int
		Body, Data   any
	}
	require.NoError(t, json.Unmarshal(b, &served))

	var out bytes.Buffer
	require.NoError(t, ts.Write(&out, "testdata/svc", "./fixed"))
	doc := out.String()
	calls := regexp.MustCompile("(?m)^  (\\w+): \\((.*)\\) => request<(.*)>\\('(\\w+)', `(.*?)`(?:, v)?\\),$").FindAllStringSubmatch(doc, -1)
	assert.Len(t, calls, len(served))
	for _, c := range calls {
		t.Run(c[1], func(t *testing.T) {
			real, ok := served[c[1]]
			require.True(t, ok)
			require.Equal(t, 200, real.Status)
			assert.Equal(t, real.Method, c[4])
			assert.Equal(t, real.Path, regexp.MustCompile(`\$\{encodeURIComponent\((\w+)\)\}`).ReplaceAllString(c[5], ":$1"))
			fits(t, doc, c[3], real.Data)
			if _, ty, ok := strings.Cut(c[2], "v: "); ok {
				fits(t, doc, ty, real.Body)
			}
		})
	}
	assert.NotContains(t, doc, "Hidden", "the type of a shadowed field")
}

// fits checks that v, read from JSON, is a value of the TypeScript type ty and
// that ty names no field that v lacks.
func fits(t *testing.T, doc, ty string, v any) {
	t.Helper()
	if alts := split(ty, " | "); len(alts) > 1 {
		if v == nil {
			assert.Contains(t, alts, "null")
			return
		}
		if alts[0][0] == '\'' {
			assert.Contains(t, alts, "'"+v.(string)+"'")
			return
		}
		require.Equal(t, "null", alts[1])
		ty = alts[0]
	}
	switch v := v.(type) {
	case nil:
		assert.Equal(t, "null", ty)
	case bool:
		assert.Equal(t, "boolean", ty)
	case float64:
		assert.Equal(t, "number", ty)
	case []any:
		require.True(t, strings.HasSuffix(ty, "[]"), "%s is no array", ty)
		for _, e := range v {
			fits(t, doc, strings.TrimSuffix(ty, "[]"), e)
		}
	case string:
		if d := declared(doc, ty); d != "" {
			fits(t, doc, d, v)
			return
		}
		assert.Equal(t, "string", ty)
	case map[string]any:
		if d := declared(doc, ty); d != "" {
			ty = d
		}
		require.True(t, strings.HasPrefix(ty, "{ "), "%s is no object", ty)
		seen := map[string]bool{}
		for _, f := range split(ty[2:len(ty)-2], "; ") {
			parts := split(f, ": ")
			require.Len(t, parts, 2, f)
			key, optional := strings.CutSuffix(parts[0], "?")
			if key[0] == '\'' {
				var err error
				key, err = strconv.Unquote(`"` + strings.ReplaceAll(key[1:len(key)-1], `\'`, `'`) + `"`)
				require.NoError(t, err)
			} else {
				assert.Regexp(t, `^[A-Za-z_$][\w$]*$`, key, "a name that needs quotes")
			}
			assert.False(t, seen[key], "%s twice", key)
			seen[key] = true
			e, ok := v[key]
			assert.True(t, ok || optional, "%s is not in the JSON", key)
			if ok {
				fits(t, doc, parts[1], e)
			}
		}
		for key := range v {
			assert.True(t, seen[key], "%s is missing in TypeScript", key)
		}
	}
}

func declared(doc, name string) string {
	_, d, _ := strings.Cut(doc, "\nexport type "+name+" = ")
	d, _, _ = strings.Cut(d, "\n")
	return d
}

// split cuts s at every sep outside brackets and quotes.
func split(s, sep string) (out []string) {
	depth, quoted, from := 0, false, 0
	for i := 0; i < len(s); i++ {
		switch {
		case quoted && s[i] == '\\':
			i++
		case s[i] == '\'':
			quoted = !quoted
		case quoted:
		case strings.IndexByte("{(<", s[i]) >= 0:
			depth++
		case strings.IndexByte("})>", s[i]) >= 0:
			depth--
		case depth == 0 && strings.HasPrefix(s[i:], sep):
			out, from = append(out, s[from:i]), i+len(sep)
		}
	}
	return append(out, s[from:])
}
