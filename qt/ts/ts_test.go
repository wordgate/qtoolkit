package ts_test

import (
	"bytes"
	"os"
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
		"noanswer":   "bad/noanswer/noanswer.go:7: GET /x: get answers with none of api.OK, api.Answer, api.List",
		"twoanswers": "bad/twoanswers/twoanswers.go:18: get answers number and string",
		"getbody":    "bad/getbody/getbody.go:10: GET /x binds a body: fetch cannot send one",
		"literal":    "bad/literal/literal.go:10: GET /x: the handler is a function literal: give it a name",
		"samename":   "bad/samename/b/b.go:3: example.com/svc/bad/samename/a.Item and example.com/svc/bad/samename/b.Item are both Item in TypeScript",
		"samecall":   "bad/samecall/samecall.go:11: GET /b: two routes call get",
		"resource":   "bad/resource/resource.go:13: crud resources are not supported yet",
		"path":       "bad/path/path.go:12: GET: the path is not a constant",
		"recursive":  "bad/recursive/recursive.go:8: Category holds itself: it cannot be written inline, as a body or a local type",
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
