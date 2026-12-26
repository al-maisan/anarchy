// SPDX-License-Identifier: AGPL-3.0-or-later

// Package errlint checks the error rules of CONTRIBUTING.md that a machine
// can check, with the standard library only (go/ast, go/types). Its test
// runs it over every package of the module, so `make test` fails on a
// dropped error.
//
// What it reports, in non-test code:
//
//   - a call whose error result is dropped (a bare call, go, defer), but
//     for fmt's print functions, writers that cannot fail (strings.Builder,
//     bytes.Buffer, hash.Hash) and a deferred Close;
//   - an error assigned to _ without a comment on that line saying why;
//   - an error compared with == or != to anything but nil or io.EOF, also
//     as a switch on an error with such a case (errors.Is; a reader gives
//     a bare io.EOF, so == is the strict test for "the input ends here");
//   - a type assertion on an error, and errors.As (errors.AsType);
//   - fmt.Errorf with more error arguments than %w verbs, or with no
//     argument at all (errors.New);
//   - a call of Error(): code never acts on, cuts or copies an error text.
//
// An error is any value whose type implements error, not only the
// interface. What it cannot see is listed in CONTRIBUTING.md.
package errlint

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

var errorIface = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

// isErrorType: t is error or a type that implements it (nil is not).
func isErrorType(t types.Type) bool {
	if b, ok := t.(*types.Basic); t == nil || ok && b.Kind() == types.UntypedNil {
		return false
	}
	return types.Implements(t, errorIface)
}

type pkg struct {
	ImportPath, Export, Dir string
	GoFiles, CgoFiles       []string
	DepOnly                 bool
}

// list runs `go list -export -deps` on the patterns in dir. It returns the
// packages the patterns name and, for these and all they import, the
// export data file by import path.
func list(dir string, patterns ...string) ([]pkg, map[string]string, error) {
	cmd := exec.Command("go", append([]string{"list", "-export", "-deps", "-json=ImportPath,Export,Dir,GoFiles,CgoFiles,DepOnly"}, patterns...)...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, nil, fmt.Errorf("go list: %w: %s", err, stderr.Bytes())
	}
	exports := map[string]string{}
	var own []pkg
	for d := json.NewDecoder(bytes.NewReader(out)); ; {
		var p pkg
		if err := d.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return nil, nil, fmt.Errorf("go list: %w", err)
		}
		exports[p.ImportPath] = p.Export
		if !p.DepOnly {
			own = append(own, p)
		}
	}
	return own, exports, nil
}

// Module checks every package of the module in dir (a `go list ./...`
// there) and returns the findings as "file:line: text", sorted, and the
// files it checked (relative to dir).
func Module(dir string) (found, checked []string, err error) {
	own, exports, err := list(dir, "./...")
	if err != nil {
		return nil, nil, err
	}
	var all []string
	for _, p := range own {
		files := map[string][]byte{}
		for _, f := range append(p.GoFiles, p.CgoFiles...) {
			path := filepath.Join(p.Dir, f)
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, nil, err
			}
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return nil, nil, err
			}
			files[rel] = b
			checked = append(checked, rel)
		}
		found, err := Check(files, exports)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", p.ImportPath, err)
		}
		all = append(all, found...)
	}
	sort.Strings(all)
	return all, checked, nil
}

// Check checks the files of one package (name → source). exports maps an
// import path to its export data file (`go list -export`).
func Check(files map[string][]byte, exports map[string]string) ([]string, error) {
	fset := token.NewFileSet()
	var parsed []*ast.File
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		f, err := parser.ParseFile(fset, n, files[n], parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, f)
	}
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		if exports[path] == "" {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(exports[path])
	})
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	if _, err := (&types.Config{Importer: imp}).Check("p", fset, parsed, info); err != nil {
		return nil, err
	}
	c := &checker{fset: fset, info: info}
	for _, f := range parsed {
		c.comments = map[int]bool{}
		for _, g := range f.Comments {
			c.comments[fset.Position(g.End()).Line] = true
		}
		ast.Inspect(f, c.node)
	}
	return c.found, nil
}

type checker struct {
	fset     *token.FileSet
	info     *types.Info
	comments map[int]bool // lines of the file on which a comment ends
	found    []string
}

func (c *checker) report(n ast.Node, text string) {
	p := c.fset.Position(n.Pos())
	c.found = append(c.found, fmt.Sprintf("%s:%d: %s", p.Filename, p.Line, text))
}

func (c *checker) isError(e ast.Expr) bool { return isErrorType(c.info.TypeOf(e)) }

func (c *checker) isEOF(e ast.Expr) bool {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	v, ok := c.info.Uses[sel.Sel].(*types.Var)
	return ok && v.Pkg() != nil && v.Pkg().Path() == "io" && v.Name() == "EOF"
}

// returnsError reports whether one of the call's results is an error.
func (c *checker) returnsError(call *ast.CallExpr) bool {
	switch t := c.info.TypeOf(call).(type) {
	case *types.Tuple:
		for v := range t.Variables() {
			if isErrorType(v.Type()) {
				return true
			}
		}
	default:
		return isErrorType(t)
	}
	return false
}

// callee names a call's target: "fmt.Fprintln" for a function,
// "(bytes.Buffer).Write" for a method (the receiver type without its *).
func (c *checker) callee(call *ast.CallExpr) string {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	if s := c.info.Selections[sel]; s != nil {
		return "(" + strings.TrimPrefix(types.TypeString(s.Recv(), nil), "*") + ")." + sel.Sel.Name
	}
	if f, ok := c.info.Uses[sel.Sel].(*types.Func); ok && f.Pkg() != nil {
		return f.Pkg().Path() + "." + f.Name()
	}
	return ""
}

// mayDrop reports whether the call's error may be dropped without a word.
func (c *checker) mayDrop(call *ast.CallExpr, deferred bool) bool {
	name := c.callee(call)
	switch {
	case strings.HasPrefix(name, "fmt.Fprint"), strings.HasPrefix(name, "fmt.Print"):
		return true // a log or answer line: nowhere left to report it
	case strings.HasPrefix(name, "(strings.Builder)."), strings.HasPrefix(name, "(bytes.Buffer)."), strings.HasPrefix(name, "(hash.Hash)."):
		return true // documented: never fail
	}
	return deferred && strings.HasSuffix(name, ").Close")
}

func (c *checker) dropped(call *ast.CallExpr, deferred bool) {
	if c.returnsError(call) && !c.mayDrop(call, deferred) {
		c.report(call, "error dropped: handle it, or assign it to _ with a comment that says why")
	}
}

func (c *checker) node(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.ExprStmt:
		if call, ok := ast.Unparen(n.X).(*ast.CallExpr); ok {
			c.dropped(call, false)
		}
	case *ast.DeferStmt:
		c.dropped(n.Call, true)
	case *ast.GoStmt:
		c.dropped(n.Call, false)
	case *ast.AssignStmt:
		c.assign(n, n.Lhs, n.Rhs)
	case *ast.ValueSpec:
		lhs := make([]ast.Expr, len(n.Names))
		for i, id := range n.Names {
			lhs[i] = id
		}
		c.assign(n, lhs, n.Values)
	case *ast.BinaryExpr:
		if (n.Op == token.EQL || n.Op == token.NEQ) && c.isError(n.X) && c.isError(n.Y) && !c.isEOF(n.X) && !c.isEOF(n.Y) {
			c.report(n, "error compared with "+n.Op.String()+": use errors.Is")
		}
	case *ast.SwitchStmt:
		if n.Tag == nil || !c.isError(n.Tag) {
			break
		}
		for _, s := range n.Body.List {
			for _, e := range s.(*ast.CaseClause).List {
				if c.isError(e) && !c.isEOF(e) {
					c.report(e, "error compared in a switch: use errors.Is")
				}
			}
		}
	case *ast.TypeAssertExpr:
		if c.isError(n.X) {
			c.report(n, "type assertion on an error: use errors.AsType")
		}
	case *ast.CallExpr:
		c.call(n)
	}
	return true
}

// assign reports an error assigned to _ on a line without a comment.
// n is the assignment or the var declaration.
func (c *checker) assign(n ast.Node, lhs, rhs []ast.Expr) {
	blank := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == "_"
	}
	drops := false
	if len(rhs) == 1 && len(lhs) > 1 {
		if t, ok := c.info.TypeOf(rhs[0]).(*types.Tuple); ok && t.Len() == len(lhs) {
			for i, l := range lhs {
				drops = drops || blank(l) && isErrorType(t.At(i).Type())
			}
		}
	} else if len(lhs) == len(rhs) {
		for i, l := range lhs {
			drops = drops || blank(l) && c.isError(rhs[i])
		}
	}
	if drops && !c.comments[c.fset.Position(n.End()).Line] {
		c.report(n, "error assigned to _ without a comment on the line that says why")
	}
}

func (c *checker) call(n *ast.CallExpr) {
	if sel, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr); ok && sel.Sel.Name == "Error" && len(n.Args) == 0 {
		if c.isError(sel.X) {
			c.report(n, "Error() called: print the error, or tell errors apart with errors.Is or errors.AsType")
		}
	}
	if c.callee(n) == "errors.As" {
		c.report(n, "errors.As: use errors.AsType")
	}
	if c.callee(n) != "fmt.Errorf" || len(n.Args) == 0 {
		return
	}
	v := c.info.Types[n.Args[0]].Value
	if v == nil || v.Kind() != constant.String {
		return // a format that is not a constant: not judged
	}
	format := strings.ReplaceAll(constant.StringVal(v), "%%", "") // %%w is no verb
	if len(n.Args) == 1 && !strings.Contains(format, "%") {
		c.report(n, "fmt.Errorf without an argument: use errors.New")
	}
	errs := 0
	for _, a := range n.Args[1:] {
		if c.isError(a) {
			errs++
		}
	}
	if errs > strings.Count(format, "%w") {
		c.report(n, "fmt.Errorf with an error and no %w for it")
	}
}
