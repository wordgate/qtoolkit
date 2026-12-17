package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/qt/gen"
)

func connect(t *testing.T, root, config string) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := newServer(root, config).Connect(ctx, st, nil)
	require.NoError(t, err)
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	require.NoError(t, err)
	t.Cleanup(func() { cs.Close() })
	return cs
}

func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(root, p)
			m[rel] = string(b)
		}
		return nil
	})
	return m
}

func TestMCP_MakeAPI(t *testing.T) {
	args := map[string]any{
		"name":    "Course",
		"fields":  []string{"title:string:required,max=200", "level:string:oneof=a|b,default=a"},
		"actions": []string{"publish"},
	}
	viaMCP := t.TempDir()
	res, err := connect(t, viaMCP, "").CallTool(context.Background(), &mcp.CallToolParams{Name: "make_api", Arguments: args})
	require.NoError(t, err)
	require.False(t, res.IsError, "%+v", res.Content)

	viaGen := t.TempDir()
	files, err := gen.Make(viaGen, gen.Options{Name: "Course", Fields: []string{"title:string:required,max=200", "level:string:oneof=a|b,default=a"}, Actions: []string{"publish"}})
	require.NoError(t, err)
	assert.Equal(t, tree(t, viaGen), tree(t, viaMCP), "same files as the CLI")

	var out struct {
		Files []struct{ Path, Status, Content string }
	}
	raw, _ := json.Marshal(res.StructuredContent)
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Len(t, out.Files, len(files))
	for i, f := range files {
		assert.Equal(t, f.Path, out.Files[i].Path)
		assert.Equal(t, "created", out.Files[i].Status)
		assert.Empty(t, out.Files[i].Content, "content is returned for a dry run only")
	}
}

func TestMCP_DryRunReturnsContentAndWritesNothing(t *testing.T) {
	root := t.TempDir()
	res, err := connect(t, root, "").CallTool(context.Background(), &mcp.CallToolParams{
		Name: "make_api", Arguments: map[string]any{"name": "Course", "dryRun": true}})
	require.NoError(t, err)
	require.False(t, res.IsError)
	raw, _ := json.Marshal(res.StructuredContent)
	assert.Contains(t, string(raw), "dry-run")
	assert.Contains(t, string(raw), "package course")
	assert.Empty(t, tree(t, root))
}

func TestMCP_RefusesPathsOutsideRoot(t *testing.T) {
	root := t.TempDir()
	res, err := connect(t, root, "").CallTool(context.Background(), &mcp.CallToolParams{
		Name: "make_api", Arguments: map[string]any{"name": "Course", "dir": "../x"}})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Empty(t, tree(t, root))
}

// The tool takes no DSN, and a failing connection says nothing about it.
func TestMCP_NoDSNInTheToolOrItsErrors(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config.yml")
	require.NoError(t, os.WriteFile(config, []byte("database:\n  dsn: qtprobeuser:s3cr3tpw@tcp(127.0.0.1:1)/db\n"), 0o600))
	cs := connect(t, root, config)

	tools, err := cs.ListTools(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, tools.Tools, 1)
	assert.Equal(t, "make_api", tools.Tools[0].Name)
	schema, _ := json.Marshal(tools.Tools[0].InputSchema)
	assert.NotContains(t, string(schema), "dsn")
	assert.NotContains(t, string(schema), "DSN")
	assert.Contains(t, string(schema), "table")

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "make_api", Arguments: map[string]any{"name": "Course", "table": "courses"}})
	require.NoError(t, err)
	require.True(t, res.IsError)
	text, _ := json.Marshal(res.Content)
	for _, s := range []string{"s3cr3tpw", "qtprobeuser", "127.0.0.1:1"} {
		assert.NotContains(t, string(text), s)
	}
}
