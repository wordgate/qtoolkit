// Command qt generates crud resources (qt make api, and qt mcp for editors) and
// the TypeScript calls of a service (qt ts).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/wordgate/qtoolkit/qt/gen"
	"github.com/wordgate/qtoolkit/qt/ts"
)

func main() {
	if err := root(os.Stdout).ExecuteContext(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "qt:", err)
		os.Exit(1)
	}
}

func root(out io.Writer) *cobra.Command {
	cmd := &cobra.Command{Use: "qt", SilenceUsage: true, SilenceErrors: true}
	cmd.SetOut(out)
	cmd.AddCommand(makeCmd(out))
	cmd.AddCommand(mcpCmd())
	cmd.AddCommand(tsCmd(out))
	return cmd
}

func mcpCmd() *cobra.Command {
	var config string
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve make_api over stdio; the repository root is the current directory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return newServer(".", config).Run(cmd.Context(), &mcp.StdioTransport{})
		},
	}
	cmd.Flags().StringVar(&config, "config", "config.yml", "viper config file that holds database.dsn, read only for a table")
	return cmd
}

func tsCmd(out io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "ts [packages]",
		Short: "Write the TypeScript types and calls of the gin routes to stdout",
		Long: `Write the TypeScript types and calls of the gin routes to stdout.

Run it in the module root. The packages (default ./...) must include the code
that builds the router. The file imports request(method, path, body?) from
./client. Nothing is written when a route cannot be read.`,
		Example: "  qt ts ./internal/... > web/packages/api/src/gen.ts",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				args = []string{"./..."}
			}
			return ts.Write(out, ".", args...)
		},
	}
}

func makeCmd(out io.Writer) *cobra.Command {
	make := &cobra.Command{Use: "make", Short: "Generate code"}
	var o gen.Options
	var config string
	api := &cobra.Command{
		Use:   "api Name [field ...]",
		Short: "Generate a crud resource below the current directory",
		Long: `Generate a crud resource below the current directory.

A field is name:type[:rule,...]. Types: string text int int64 bool time json.
Rules: required max=N min=N oneof=a|b default=x unique index filter create readonly.
Money is int64 in the smallest unit.

With --from-table the columns come from the database named by database.dsn in
the config file; give no fields then.`,
		Example: "  qt make api Course title:string:required,max=200 credits:int level:string:oneof=a|b,default=a --action publish",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o.Name, o.Fields = args[0], args[1:]
			if o.Table != "" {
				dsn, err := databaseDSN(config)
				if err != nil {
					return err
				}
				o.DSN = dsn
			}
			files, err := gen.Make(".", o)
			if err != nil {
				return err
			}
			for _, f := range files {
				fmt.Fprintf(out, "%-8s %s\n", f.Status, f.Path)
			}
			if !o.DryRun {
				for _, step := range nextSteps(".", makeInput{Name: o.Name, Table: o.Table, Tenant: o.Tenant, Actions: o.Actions}, files) {
					fmt.Fprintln(out, "next:", step)
				}
			}
			return nil
		},
	}
	fl := api.Flags()
	fl.StringSliceVar(&o.Actions, "action", nil, "extra verb, POST /:id/<action> (repeatable)")
	fl.StringVar(&o.Table, "from-table", "", "read the columns of this table; the DSN is database.dsn of --config")
	fl.StringSliceVar(&o.Writable, "writable", nil, "with --from-table: the columns a client may write; every other one is read-only")
	fl.StringVar(&config, "config", "config.yml", "viper config file that holds database.dsn")
	fl.BoolVar(&o.Tenant, "tenant", false, "one tenant per row")
	fl.StringVar(&o.Dir, "dir", "", "directory of the package (default internal)")
	fl.BoolVar(&o.DryRun, "dry-run", false, "show what would be written")
	make.AddCommand(api)
	return make
}

// databaseDSN reads database.dsn. Errors name the file and never repeat its
// content, which may hold the password.
func databaseDSN(file string) (string, error) {
	v := viper.New()
	v.SetConfigFile(file)
	if err := v.ReadInConfig(); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("config file %s not found", file)
		}
		return "", fmt.Errorf("cannot read config file %s", file)
	}
	dsn := v.GetString("database.dsn")
	if dsn == "" {
		return "", fmt.Errorf("database.dsn is not set in %s", file)
	}
	return dsn, nil
}
