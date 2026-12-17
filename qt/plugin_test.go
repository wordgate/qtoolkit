package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	skillFile  = "../plugin/skills/api/SKILL.md"
	pluginFile = "../plugin/.claude-plugin/plugin.json"
)

// section is what lies between the rules markers of the skill.
func section(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(skillFile)
	require.NoError(t, err)
	m := regexp.MustCompile(`(?s)<!-- rules:start -->\n(.*?)<!-- rules:end -->`).FindSubmatch(b)
	require.NotNil(t, m, "SKILL.md has no rules section between the markers")
	return string(m[1])
}

// One source: qt/rules.md. The tool returns it, and the skill carries a copy.
func TestPlugin_RulesMatchTool(t *testing.T) {
	res, err := connect(t, t.TempDir(), "").CallTool(context.Background(), &mcp.CallToolParams{
		Name: "make_api", Arguments: map[string]any{"name": "Course", "dryRun": true}})
	require.NoError(t, err)
	require.False(t, res.IsError)
	var out struct {
		Rules string
		Next  []string
	}
	raw, _ := json.Marshal(res.StructuredContent)
	require.NoError(t, json.Unmarshal(raw, &out))

	assert.NotEmpty(t, out.Rules)
	assert.Equal(t, strings.TrimSpace(out.Rules), strings.TrimSpace(section(t)))
	assert.Equal(t, strings.TrimSpace(rules), strings.TrimSpace(out.Rules))
	assert.NotEmpty(t, out.Next)
}

func TestPlugin_NextNamesTheFilesAndTheCommands(t *testing.T) {
	res, err := connect(t, t.TempDir(), "").CallTool(context.Background(), &mcp.CallToolParams{
		Name: "make_api", Arguments: map[string]any{"name": "Course", "actions": []string{"publish"}}})
	require.NoError(t, err)
	var out struct{ Next []string }
	raw, _ := json.Marshal(res.StructuredContent)
	require.NoError(t, json.Unmarshal(raw, &out))
	all := strings.Join(out.Next, "\n")
	for _, want := range []string{`Resource.Mount(api, "/courses", db)`, "kit.Required()", "AutoMigrate", "internal/course/hooks.go", "internal/course/actions.go", "go test ./internal/course/"} {
		assert.Contains(t, all, want)
	}
}

type pluginJSON struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	MCPServers map[string]struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	} `json:"mcpServers"`
}

// The command of plugin.json starts a server that lists make_api. The pinned
// module version is replaced by the local build.
func TestPlugin_ServerAnswers(t *testing.T) {
	b, err := os.ReadFile(pluginFile)
	require.NoError(t, err)
	var p pluginJSON
	require.NoError(t, json.Unmarshal(b, &p))
	srv, ok := p.MCPServers["qt"]
	require.True(t, ok)
	assert.Equal(t, "go", srv.Command)

	pinned := regexp.MustCompile(`^github\.com/wordgate/qtoolkit/qt@v\d+\.\d+\.\d+$`)
	var args []string
	n := 0
	for _, a := range srv.Args {
		if pinned.MatchString(a) {
			a, n = ".", n+1
		}
		args = append(args, a)
	}
	require.Equal(t, 1, n, "the command runs a pinned version of qt, not @latest: %v", srv.Args)
	assert.Equal(t, "mcp", srv.Args[len(srv.Args)-1])

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, srv.Command, args...)
	cmd.Dir = "." // the qt module, where "go run ." finds the server
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	require.NoError(t, err)
	defer cs.Close()
	tools, err := cs.ListTools(ctx, nil)
	require.NoError(t, err)
	require.Len(t, tools.Tools, 1)
	assert.Equal(t, "make_api", tools.Tools[0].Name)
}

func TestPlugin_NextForATenantResource(t *testing.T) {
	res, err := connect(t, t.TempDir(), "").CallTool(context.Background(), &mcp.CallToolParams{
		Name: "make_api", Arguments: map[string]any{"name": "Course", "tenant": true, "fields": []string{"title:string:unique"}}})
	require.NoError(t, err)
	require.False(t, res.IsError, "%+v", res.Content)
	var out struct{ Next []string }
	raw, _ := json.Marshal(res.StructuredContent)
	require.NoError(t, json.Unmarshal(raw, &out))
	all := strings.Join(out.Next, "\n")
	for _, want := range []string{"tenant.Guard(db)", "tenant.Bind(", `Resource.Mount(api, "/courses", s)`, "go test ./internal/course/"} {
		assert.Contains(t, all, want)
	}
	assert.NotContains(t, all, "Mount(router")
	for _, want := range []string{"kit.Required()", "example/internal/access/access.go", "<your module>/internal/course"} {
		assert.Contains(t, all, want)
	}
	assert.NotContains(t, all, "tenantOfUser")
}

func TestPlugin_NextNamesTheModuleOfTheService(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/svc\n\ngo 1.26.0\n"), 0o644))
	res, err := connect(t, root, "").CallTool(context.Background(), &mcp.CallToolParams{
		Name: "make_api", Arguments: map[string]any{"name": "Course", "fields": []string{"title:string"}}})
	require.NoError(t, err)
	raw, _ := json.Marshal(res.StructuredContent)
	assert.Contains(t, string(raw), "from package example.com/svc/internal/course")
	assert.NotContains(t, string(raw), "<your module>")
}

func TestPlugin_RulesSaySignInWithCrudtestWith(t *testing.T) {
	assert.Contains(t, rules, "crudtest.With(")
}
