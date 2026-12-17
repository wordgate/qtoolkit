package main

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wordgate/qtoolkit/qt/gen"
)

// makeInput is gen.Options without the DSN: a tool argument would end up in the
// model's context. With table, the DSN is database.dsn of the server's config.
type makeInput struct {
	Name    string   `json:"name" jsonschema:"resource name, e.g. Course; the package is lower case"`
	Fields  []string `json:"fields,omitempty" jsonschema:"name:type[:rule,...]. Types: string text int int64 bool time json. Rules: required max=N min=N oneof=a|b default=x unique index filter create readonly. Money is int64 in the smallest unit"`
	Table   string   `json:"table,omitempty" jsonschema:"read the columns from this table instead of fields"`
	Tenant  bool     `json:"tenant,omitempty" jsonschema:"one tenant per row"`
	Actions []string `json:"actions,omitempty" jsonschema:"extra verbs, POST /:id/<action>"`
	Dir     string   `json:"dir,omitempty" jsonschema:"directory below the repository root, default internal"`
	DryRun  bool     `json:"dryRun,omitempty" jsonschema:"return the files without writing them"`
}

type fileResult struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	Content string `json:"content,omitempty"`
}

type makeOutput struct {
	Files []fileResult `json:"files"`
}

// newServer serves make_api for the repository at root. config is the viper
// file that holds database.dsn, read only when a table is asked for.
func newServer(root, config string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "qt", Version: "1"}, nil)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "make_api",
		Description: "Generate a crud resource (model, resource, hooks, actions, factory, contract test) below the repository root. Never overwrites a file.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in makeInput) (*mcp.CallToolResult, makeOutput, error) {
		o := gen.Options{Name: in.Name, Fields: in.Fields, Table: in.Table, Tenant: in.Tenant,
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
		out := makeOutput{Files: []fileResult{}}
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
