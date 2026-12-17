package main

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wordgate/qtoolkit/qt/gen"
)

// makeInput is gen.Options without the DSN: a tool argument would end up in the
// model's context. With table, the DSN is database.dsn of the server's config.
type makeInput struct {
	Name     string   `json:"name" jsonschema:"resource name, e.g. Course; the package is lower case"`
	Fields   []string `json:"fields,omitempty" jsonschema:"name:type[:rule,...]. Types: string text int int64 bool time json. Rules: required max=N min=N oneof=a|b default=x unique index filter create readonly. Money is int64 in the smallest unit"`
	Table    string   `json:"table,omitempty" jsonschema:"read the columns from this table instead of fields"`
	Writable []string `json:"writable,omitempty" jsonschema:"with table: the columns a client may write; every other column is read-only"`
	Tenant   bool     `json:"tenant,omitempty" jsonschema:"one tenant per row"`
	Actions  []string `json:"actions,omitempty" jsonschema:"extra verbs, POST /:id/<action>"`
	Dir      string   `json:"dir,omitempty" jsonschema:"directory below the repository root, default internal"`
	DryRun   bool     `json:"dryRun,omitempty" jsonschema:"return the files without writing them"`
}

type fileResult struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	Content string `json:"content,omitempty"`
}

// rules is the one text of the rules for the files this tool writes. The skill
// of the plugin carries a copy, which a test keeps equal.
//
//go:embed rules.md
var rules string

type makeOutput struct {
	Files []fileResult `json:"files"`
	Rules string       `json:"rules"`
	Next  []string     `json:"next"`
}

// nextSteps names what to do with the files, whichever file the caller read.
func nextSteps(root string, in makeInput, files []gen.File) []string {
	if len(files) == 0 {
		return nil
	}
	dir := path.Dir(files[0].Path)
	urlPath := gen.URLPath(gen.Options{Name: in.Name, Table: in.Table})
	mount := fmt.Sprintf("api := router.Group(\"/api\", kit.Required()); Resource.Mount(api, \"/%s\", db)", urlPath)
	pkg := modulePath(root)
	if pkg == "" {
		pkg = "<your module>"
	}
	pkg += "/" + dir
	next := []string{fmt.Sprintf("Mount it behind the login: %s, from package %s. kit.Required() is from the auth module, or use the service's own sign-in middleware; who may do what goes into Use in resource.go. Mounted on a bare router it is open to everybody", mount, pkg)}
	if in.Table == "" {
		next = append(next, "Create the table: db.AutoMigrate on the model, or the service's own migrations")
	}
	// A table with a tenant_id column is a tenant resource without the flag.
	if in.Tenant || files[0].Tenant {
		next = []string{fmt.Sprintf("Migrate with the shared handle db, serve from the guarded one: s, err := tenant.Guard(db); api := router.Group(\"/api\", kit.Required(), tenant.Bind(resolver)); Resource.Mount(api, \"/%s\", s), from package %s. kit.Required() is from the auth module. The resolver must look the membership up on the guarded handle, inside the requested tenant (the shared handle answers ErrUnsafe); see func Tenant in github.com/wordgate/qtoolkit example/internal/access/access.go", urlPath, pkg)}
	}
	if in.Table != "" {
		next = append(next, fmt.Sprintf("Read the top of %s/model.go: it says whether AutoMigrate is safe on this table. Only the columns named in writable carry a crud tag; a column that clients must never read needs json:\"-\"", dir))
	}
	next = append(next, fmt.Sprintf("Write the business rules in %s/hooks.go", dir))
	if len(in.Actions) > 0 {
		next = append(next, fmt.Sprintf("Write the actions in %s/actions.go and the TestAction stubs in %s/api_test.go", dir, dir))
	}
	return append(next, fmt.Sprintf("Run: go test ./%s/", dir))
}

// modulePath is the module line of root/go.mod, or "" when there is none.
func modulePath(root string) string {
	b, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "module" {
			return strings.Trim(f[1], `"`)
		}
	}
	return ""
}

// newServer serves make_api for the repository at root. config is the viper
// file that holds database.dsn, read only when a table is asked for.
func newServer(root, config string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "qt", Version: "1"}, nil)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "make_api",
		Description: "Generate a crud resource (model, resource, hooks, actions, factory, contract test) below the repository root. Never overwrites a file.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in makeInput) (*mcp.CallToolResult, makeOutput, error) {
		o := gen.Options{Name: in.Name, Fields: in.Fields, Table: in.Table, Writable: in.Writable, Tenant: in.Tenant,
			Actions: in.Actions, Dir: in.Dir, DryRun: in.DryRun}
		if in.Table != "" {
			dsn, err := databaseDSN(config)
			if err != nil {
				return nil, makeOutput{}, err
			}
			o.DSN = dsn
		}
		files, err := gen.Make(root, o)
		if err != nil {
			return nil, makeOutput{}, err
		}
		out := makeOutput{Files: []fileResult{}, Rules: rules, Next: nextSteps(root, in, files)}
		for _, f := range files {
			r := fileResult{Path: f.Path, Status: f.Status}
			if in.DryRun {
				r.Content = f.Content
			}
			out.Files = append(out.Files, r)
		}
		return nil, out, nil
	})
	return s
}
