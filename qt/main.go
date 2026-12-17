// Command qt generates crud resources: qt make api, and qt mcp for editors.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"github.com/wordgate/qtoolkit/qt/gen"
)

func main() {
	if err := root(os.Stdout).Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "qt:", err)
		os.Exit(1)
	}
}

func root(out io.Writer) *cobra.Command {
	cmd := &cobra.Command{Use: "qt", SilenceUsage: true, SilenceErrors: true}
	cmd.SetOut(out)
	cmd.AddCommand(makeCmd(out))
	return cmd
}

func makeCmd(out io.Writer) *cobra.Command {
	make := &cobra.Command{Use: "make", Short: "Generate code"}
	var o gen.Options
	api := &cobra.Command{
		Use:   "api Name [field ...]",
		Short: "Generate a crud resource below the current directory",
		Long: `Generate a crud resource below the current directory.

A field is name:type[:rule,...]. Types: string text int int64 bool time json.
Rules: required max=N min=N oneof=a|b default=x unique index filter create readonly.
Money is int64 in the smallest unit.`,
		Example: "  qt make api Course title:string:required,max=200 credits:int level:string:oneof=a|b,default=a --action publish",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o.Name, o.Fields = args[0], args[1:]
			files, err := gen.Make(".", o)
			if err != nil {
				return err
			}
			for _, f := range files {
				fmt.Fprintf(out, "%-8s %s\n", f.Status, f.Path)
			}
			return nil
		},
	}
	fl := api.Flags()
	fl.StringSliceVar(&o.Actions, "action", nil, "extra verb, POST /:id/<action> (repeatable)")
	fl.BoolVar(&o.Tenant, "tenant", false, "one tenant per row")
	fl.StringVar(&o.Dir, "dir", "", "directory of the package (default internal)")
	fl.BoolVar(&o.DryRun, "dry-run", false, "show what would be written")
	make.AddCommand(api)
	return make
}
