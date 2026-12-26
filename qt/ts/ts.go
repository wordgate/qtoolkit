// Package ts writes the TypeScript types and calls of a gin service built on
// qtoolkit's api package, read from its Go source.
package ts

import (
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"io"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/tools/go/packages"
)

const (
	ginPkg  = "github.com/gin-gonic/gin"
	apiPkg  = "github.com/wordgate/qtoolkit/api"
	crudPkg = "github.com/wordgate/qtoolkit/crud"
)

var methods = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

type fn struct {
	body *ast.BlockStmt
	info *types.Info
}

// def is the expression a variable, parameter or field gets its value
// from; again is the place where it gets a second one.
type def struct {
	info  *types.Info
	e     ast.Expr
	again token.Pos
}

type route struct {
	method, path, name string
	in, out            string
	paged              bool
}

type field struct {
	name     string
	v        *types.Var
	tag      reflect.StructTag
	opts     []string // of the json tag
	tagged   bool     // the json tag gives the name
	depth    int      // embedded structs around it
	optional bool     // one of them is a pointer
}

type gen struct {
	dir   string
	fset  *token.FileSet
	pkgs  []*packages.Package
	fns   map[string]fn
	defs  map[string]def
	named map[string]string     // TypeScript name -> declaration
	by    map[string]string     // TypeScript name -> Go name
	open  map[*types.Named]bool // named structs being written inline
	errs  []error
}

// Write loads the packages of patterns in dir, which must include the code that
// builds the router, and writes the TypeScript file to w. Nothing is written
// when a route cannot be read.
func Write(w io.Writer, dir string, patterns ...string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	pkgs, err := packages.Load(&packages.Config{Dir: abs, Fset: fset, Mode: packages.NeedName | packages.NeedFiles |
		packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports}, patterns...)
	if err != nil {
		return err
	}
	if len(pkgs) == 0 { // go list failed before it found a package, as when go.mod needs an update
		return fmt.Errorf("no package: run go list %s in %s", strings.Join(patterns, " "), dir)
	}
	var errs []error
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		for _, e := range p.Errors {
			errs = append(errs, e)
		}
	})
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	g := &gen{dir: abs, fset: fset, pkgs: pkgs, fns: map[string]fn{}, defs: map[string]def{}, named: map[string]string{}, open: map[*types.Named]bool{},
		by: map[string]string{"Page": "qt's own Page", "PageQuery": "qt's own PageQuery"}} // what write declares itself
	g.index()
	rs := g.routes()
	if len(g.errs) > 0 {
		return errors.Join(g.errs...)
	}
	var b strings.Builder
	g.write(&b, rs)
	_, err = io.WriteString(w, b.String())
	return err
}

func (g *gen) errorf(pos token.Pos, format string, args ...any) {
	g.errs = append(g.errs, fmt.Errorf("%s: %s", g.place(pos), fmt.Sprintf(format, args...)))
}

func (g *gen) place(pos token.Pos) string {
	p := g.fset.Position(pos)
	if rel, err := filepath.Rel(g.dir, p.Filename); err == nil {
		p.Filename = rel
	}
	return fmt.Sprintf("%s:%d", p.Filename, p.Line)
}

// index finds the functions and where each variable, parameter and field gets its
// value. It keeps those of any type: a router can be held as gin.IRoutes or as an
// interface of the service.
func (g *gen) index() {
	for _, p := range g.pkgs {
		info := p.TypesInfo
		set := func(o types.Object, e ast.Expr) {
			if o == nil || info.Types[e].IsNil() {
				return
			}
			d, ok := g.defs[g.key(o)]
			switch {
			case !ok:
				d = def{info: info, e: e}
			case !d.again.IsValid():
				d.again = e.Pos()
			}
			g.defs[g.key(o)] = d
		}
		assign := func(l, e ast.Expr) {
			switch l := ast.Unparen(l).(type) {
			case *ast.Ident:
				set(info.ObjectOf(l), e)
			case *ast.SelectorExpr:
				set(info.ObjectOf(l.Sel), e)
			}
		}
		for _, f := range p.Syntax {
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.FuncDecl:
					if o, ok := info.Defs[x.Name].(*types.Func); ok && x.Body != nil {
						g.fns[o.FullName()] = fn{x.Body, info}
					}
				case *ast.AssignStmt:
					for i, l := range x.Lhs {
						assign(l, x.Rhs[min(i, len(x.Rhs)-1)]) // one call can give them all
					}
				case *ast.ValueSpec:
					for i, id := range x.Names {
						if len(x.Values) > 0 {
							assign(id, x.Values[min(i, len(x.Values)-1)])
						}
					}
				case *ast.KeyValueExpr:
					if id, ok := x.Key.(*ast.Ident); ok {
						assign(id, x.Value)
					}
				case *ast.CallExpr:
					if f := callee(info, x.Fun); f != nil {
						params := f.Origin().Signature().Params()
						for i := range min(params.Len(), len(x.Args)) {
							set(params.At(i), x.Args[i])
						}
					}
				}
				return true
			})
		}
	}
}

// key names an object by its place, the same for every package that sees it.
func (g *gen) key(o types.Object) string {
	p := g.fset.Position(o.Pos())
	return fmt.Sprint(p.Filename, ":", p.Offset, ":", o.Name())
}

func is(t types.Type, pkg, name string) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == pkg && n.Obj().Name() == name
}

func callee(info *types.Info, e ast.Expr) *types.Func {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		f, _ := info.Uses[x].(*types.Func)
		return f
	case *ast.SelectorExpr:
		f, _ := info.Uses[x.Sel].(*types.Func)
		return f
	case *ast.IndexExpr:
		return callee(info, x.X)
	case *ast.IndexListExpr:
		return callee(info, x.X)
	}
	return nil
}

func text(info *types.Info, e ast.Expr) (string, bool) {
	if v := info.Types[e].Value; v != nil && v.Kind() == constant.String {
		return constant.StringVal(v), true
	}
	return "", false
}

const notConstant = "the path is not a constant"

// base is the path of a router expression; problem says why it cannot be
// followed back to gin.New or gin.Default.
func (g *gen) base(info *types.Info, e ast.Expr, depth int) (base, problem string) {
	if depth > 50 {
		return "", notConstant
	}
	var o types.Object
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		o = info.ObjectOf(x)
	case *ast.SelectorExpr:
		o = info.ObjectOf(x.Sel)
	case *ast.CallExpr:
		f := callee(info, x.Fun)
		switch {
		case f == nil || f.Pkg() == nil || f.Pkg().Path() != ginPkg:
			return "", notConstant
		case f.Name() == "New" || f.Name() == "Default":
			return "/", ""
		case f.Name() == "Group":
			return g.join(info, x, depth+1)
		}
		return "", notConstant
	}
	if o != nil {
		if d, ok := g.defs[g.key(o)]; ok {
			if d.again.IsValid() {
				return "", fmt.Sprintf("%s gets a second router at %s", o.Name(), g.place(d.again))
			}
			return g.base(d.info, d.e, depth+1)
		}
	}
	return "", notConstant
}

// join is the path of c, a call of Group, GET and so on: that of its router and
// its first argument, joined as gin does (joinPaths in its utils.go).
func (g *gen) join(info *types.Info, c *ast.CallExpr, depth int) (joined, problem string) {
	b, problem := g.base(info, c.Fun.(*ast.SelectorExpr).X, depth)
	if problem != "" {
		return "", problem
	}
	p, ok := text(info, c.Args[0])
	switch {
	case !ok:
		return "", notConstant
	case p == "":
		return b, ""
	}
	joined = path.Join(b, p)
	if strings.HasSuffix(p, "/") && !strings.HasSuffix(joined, "/") {
		joined += "/"
	}
	return joined, ""
}

func (g *gen) routes() (rs []route) {
	calls := map[string]route{}
	for _, p := range g.pkgs {
		info := p.TypesInfo
		for _, f := range p.Syntax {
			ast.Inspect(f, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				m := callee(info, c.Fun)
				if m == nil || m.Pkg() == nil {
					return true
				}
				if m.Pkg().Path() == crudPkg && m.Name() == "Mount" {
					g.errorf(c.Pos(), "crud resources are not supported yet")
					return true
				}
				if m.Pkg().Path() != ginPkg || !slices.Contains(methods, m.Name()) || len(c.Args) < 2 {
					return true
				}
				last := ast.Unparen(c.Args[len(c.Args)-1])
				r := route{method: m.Name()}
				var problem string
				if r.path, problem = g.join(info, c, 0); problem != "" {
					g.errorf(c.Pos(), "%s: %s", r.method, problem)
					return true
				}
				if _, ok := last.(*ast.FuncLit); ok {
					g.errorf(c.Pos(), "%s %s: the handler is a function literal: give it a name", r.method, r.path)
					return true
				}
				h := callee(info, last)
				if h == nil || g.fns[h.FullName()].body == nil {
					return true // made by a call or by a kit: the front end writes it by hand
				}
				r.name = h.Name()
				g.read(&r, g.fns[h.FullName()], map[string]bool{})
				switch prev, dup := calls[r.name]; {
				case dup:
					g.errorf(c.Pos(), "%s %s: two routes call %s: %s %s is the other", r.method, r.path, r.name, prev.method, prev.path)
				case r.out == "":
					g.errorf(c.Pos(), "%s %s: %s answers with none of api.OK, api.Answer, api.List", r.method, r.path, r.name)
				case r.method == "GET" && r.in != "":
					g.errorf(c.Pos(), "%s %s binds a body: fetch cannot send one", r.method, r.path)
				}
				calls[r.name] = r
				rs = append(rs, r)
				return true
			})
		}
	}
	sort.SliceStable(rs, func(i, j int) bool {
		if rs[i].path != rs[j].path {
			return rs[i].path < rs[j].path
		}
		return rs[i].method < rs[j].method
	})
	return rs
}

// read finds what a handler binds and answers, also in the functions of the
// loaded packages that it hands its context to.
func (g *gen) read(r *route, f fn, seen map[string]bool) {
	ast.Inspect(f.body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok || len(c.Args) == 0 || f.info.TypeOf(c.Args[0]) == nil || !is(f.info.TypeOf(c.Args[0]), ginPkg, "Context") {
			return true
		}
		h := callee(f.info, c.Fun)
		if h == nil || h.Pkg() == nil {
			return true
		}
		if h.Pkg().Path() == apiPkg {
			out := ""
			switch h.Name() {
			case "Bind":
				r.in = g.ts(f.info.TypeOf(c.Args[1]), true)
			case "OK", "Answer":
				out = g.value(r, f, c.Args[1])
			case "List":
				out = "Page<" + strings.TrimSuffix(g.value(r, f, c.Args[1]), "[]") + ">"
			case "PageFrom":
				r.paged = true
			}
			if out != "" && r.out != "" && out != r.out {
				g.errorf(c.Pos(), "%s answers %s and %s", r.name, r.out, out)
			}
			if out != "" {
				r.out = out
			}
		} else if b, ok := g.fns[h.FullName()]; ok && !seen[h.FullName()] {
			seen[h.FullName()] = true
			g.read(r, b, seen)
		}
		return true
	})
}

// value is the type of an answer; a gin.H literal has the types of its values.
func (g *gen) value(r *route, f fn, e ast.Expr) string {
	if l, ok := ast.Unparen(e).(*ast.CompositeLit); ok && is(f.info.TypeOf(l), ginPkg, "H") {
		var b []string
		for _, el := range l.Elts {
			kv := el.(*ast.KeyValueExpr)
			k, ok := text(f.info, kv.Key)
			if !ok {
				g.errorf(kv.Pos(), "%s: the key is not a constant", r.name)
			}
			b = append(b, property(k)+": "+g.value(r, f, kv.Value))
		}
		return "{ " + strings.Join(b, "; ") + " }"
	}
	if f.info.Types[e].IsNil() {
		return "null"
	}
	return g.ts(f.info.TypeOf(e), false)
}

// ts is the TypeScript type of t; in is true for a body, whose fields are
// optional unless required and whose structs are written inline.
func (g *gen) ts(t types.Type, in bool) string {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	t = types.Unalias(t)
	if is(t, "time", "Time") {
		return "string"
	}
	n, _ := t.(*types.Named)
	if n != nil {
		for _, m := range []string{"MarshalJSON", "MarshalText"} {
			if o, _, _ := types.LookupFieldOrMethod(types.NewPointer(t), true, nil, m); o != nil {
				return "unknown"
			}
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		switch {
		case u.Info()&types.IsString != 0 && n != nil:
			return g.declare(n, func() string { return g.enum(n) })
		case u.Info()&types.IsString != 0:
			return "string"
		case u.Info()&types.IsBoolean != 0:
			return "boolean"
		case u.Info()&types.IsNumeric != 0:
			return "number"
		}
	case *types.Slice:
		if b, ok := u.Elem().Underlying().(*types.Basic); ok && b.Kind() == types.Byte {
			return "string" // base64
		}
		return g.list(u.Elem(), in)
	case *types.Array:
		return g.list(u.Elem(), in) // of bytes too: numbers
	case *types.Map:
		return "Record<string, " + g.ts(u.Elem(), in) + ">"
	case *types.Struct:
		switch {
		case n == nil:
			return g.object(u, in)
		case in || n.Obj().Parent() != n.Obj().Pkg().Scope() || n.TypeArgs().Len() > 0:
			if g.open[n.Origin()] {
				g.errorf(n.Obj().Pos(), "%s holds itself: it cannot be written inline, as a body or a local type", n.Obj().Name())
				return "unknown"
			}
			g.open[n.Origin()] = true
			defer delete(g.open, n.Origin())
			return g.object(u, in)
		}
		return g.declare(n, func() string { return g.object(u, false) })
	}
	return "unknown"
}

func (g *gen) list(elem types.Type, in bool) string {
	e := g.ts(elem, in)
	if strings.Contains(e, "|") {
		e = "(" + e + ")"
	}
	return e + "[]"
}

// declare writes the type once under its Go name with an upper-case first letter.
func (g *gen) declare(n *types.Named, body func() string) string {
	o := n.Obj()
	name, full := strings.ToUpper(o.Name()[:1])+o.Name()[1:], o.Pkg().Path()+"."+o.Name()
	switch prev, ok := g.by[name]; {
	case ok && prev != full:
		g.errorf(o.Pos(), "%s and %s are both %s in TypeScript", prev, full, name)
	case !ok:
		g.by[name] = full
		g.named[name] = body()
	}
	return name
}

// enum is the union of the constants of a string type.
func (g *gen) enum(n *types.Named) string {
	var vs []string
	s := n.Obj().Pkg().Scope()
	for _, name := range s.Names() {
		if c, ok := s.Lookup(name).(*types.Const); ok && types.Identical(c.Type(), n) {
			vs = append(vs, quote(constant.StringVal(c.Val())))
		}
	}
	if len(vs) == 0 {
		return "string"
	}
	return strings.Join(vs, " | ")
}

func quote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`).Replace(s) + "'"
}

var identifier = regexp.MustCompile(`^[A-Za-z_$][\w$]*$`)

// property is the name of a field in a TypeScript object type.
func property(name string) string {
	if identifier.MatchString(name) {
		return name
	}
	return quote(name)
}

func (g *gen) object(u *types.Struct, in bool) string {
	var b []string
	for _, f := range visible(fields(u, 0)) {
		_, ptr := f.v.Type().(*types.Pointer)
		name, ty := property(f.name), g.ts(f.v.Type(), in)
		if slices.Contains(f.opts, "string") && ty != "unknown" && quotable(f.v.Type()) {
			ty = "string"
		}
		omit := slices.Contains(f.opts, "omitempty") || slices.Contains(f.opts, "omitzero")
		optional := f.optional || !in && omit ||
			in && !slices.Contains(strings.Split(f.tag.Get("binding"), ","), "required")
		if !in && !omit && ptr {
			ty += " | null"
		}
		if optional {
			name += "?"
		}
		b = append(b, name+": "+ty)
	}
	if len(b) == 0 {
		return "Record<string, never>"
	}
	return "{ " + strings.Join(b, "; ") + " }"
}

// fields are the fields of u and of the structs it embeds, as encoding/json
// finds them. Those of an embedded pointer are left out of an answer when it is
// nil, so they are optional.
func fields(u *types.Struct, depth int) (out []field) {
	for i := range u.NumFields() {
		v, tag := u.Field(i), reflect.StructTag(u.Tag(i))
		if tag.Get("json") == "-" || !v.Exported() && !v.Embedded() {
			continue
		}
		name, opts, _ := strings.Cut(tag.Get("json"), ",")
		if strings.ContainsFunc(name, notInName) {
			name = ""
		}
		t := v.Type()
		p, ptr := t.(*types.Pointer)
		if ptr {
			t = p.Elem()
		}
		if s, ok := t.Underlying().(*types.Struct); ok && v.Embedded() && name == "" {
			for _, f := range fields(s, depth+1) {
				f.optional = f.optional || ptr
				out = append(out, f)
			}
			continue
		}
		if !v.Exported() {
			continue
		}
		f := field{name: name, v: v, tag: tag, opts: strings.Split(opts, ","), tagged: name != "", depth: depth}
		if name == "" {
			f.name = v.Name()
		}
		out = append(out, f)
	}
	return out
}

// notInName is true for what encoding/json does not take in the name of a tag:
// it uses the name of the field then (isValidTag in its encode.go).
func notInName(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", r)
}

// visible keeps the field that encoding/json writes for a name: the outermost,
// among several there the only one with a tag, else none.
func visible(all []field) (out []field) {
	for i, f := range all {
		if !slices.ContainsFunc(all[:i], func(o field) bool { return hides(o, f) }) &&
			!slices.ContainsFunc(all[i+1:], func(o field) bool { return hides(o, f) }) {
			out = append(out, f)
		}
	}
	return out
}

func hides(o, f field) bool {
	return o.name == f.name && (o.depth < f.depth || o.depth == f.depth && (o.tagged || !f.tagged))
}

// quotable is true for the types that the option string of a json tag puts in quotes.
func quotable(t types.Type) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&(types.IsString|types.IsBoolean|types.IsInteger|types.IsFloat) != 0
}

var param = regexp.MustCompile(`[:*](\w+)`)

func (g *gen) write(b *strings.Builder, rs []route) {
	b.WriteString("// Written by qt ts from the Go code. Do not edit.\nimport { request } from './client'\n\n")
	b.WriteString("export interface Page<T> { items: T[]; pagination: { page: number; pageSize: number; total: number } }\n")
	b.WriteString("export interface PageQuery { page: number; pageSize: number }\n")
	names := make([]string, 0, len(g.named))
	for n := range g.named {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(b, "export type %s = %s\n", n, g.named[n])
	}
	b.WriteString("\nexport const server = {\n")
	for _, r := range rs {
		var args []string
		for _, m := range param.FindAllStringSubmatch(r.path, -1) {
			args = append(args, m[1]+": string")
		}
		path, body := param.ReplaceAllString(r.path, "$${encodeURIComponent($1)}"), ""
		if r.in != "" {
			args, body = append(args, "v: "+r.in), ", v"
		}
		if r.paged {
			args, path = append(args, "q: PageQuery"), path+"?page=${q.page}&pageSize=${q.pageSize}"
		}
		fmt.Fprintf(b, "  %s: (%s) => request<%s>('%s', `%s`%s),\n", r.name, strings.Join(args, ", "), r.out, r.method, path, body)
	}
	b.WriteString("}\n")
}
