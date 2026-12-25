package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

const repoModulePrefix = "github.com/AttODao/ace-lab/"

var errorIface = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

func repoRootDir(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
}

type listedPkg struct {
	ImportPath   string
	Name         string
	Dir          string
	ForTest      string
	Export       string
	GoFiles      []string
	TestGoFiles  []string
	XTestGoFiles []string
}

type hybridImporter struct {
	fset       *token.FileSet
	localPkgs  map[string]listedPkg
	localCache map[string]*types.Package
	inProgress map[string]bool
	gcImp      types.Importer
	stdImp     types.Importer
	exports    map[string]string
}

func newHybridImporter(fset *token.FileSet, localPkgs map[string]listedPkg, exports map[string]string) *hybridImporter {
	var gcImp types.Importer
	if len(exports) > 0 {
		gcImp = importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
			expPath, ok := exports[path]
			if !ok {
				return nil, fmt.Errorf("missing export data for %s", path)
			}
			return os.Open(expPath)
		})
	}
	return &hybridImporter{
		fset:       fset,
		localPkgs:  localPkgs,
		localCache: make(map[string]*types.Package),
		inProgress: make(map[string]bool),
		gcImp:      gcImp,
		stdImp:     importer.Default(),
		exports:    exports,
	}
}

func (h *hybridImporter) Import(path string) (*types.Package, error) {
	if strings.HasPrefix(path, repoModulePrefix) {
		if pkg, ok := h.localCache[path]; ok {
			return pkg, nil
		}
		if h.inProgress[path] {
			return nil, fmt.Errorf("import cycle involving %s", path)
		}
		lp, ok := h.localPkgs[path]
		if !ok {
			return nil, fmt.Errorf("local package %s not found in go list output", path)
		}
		h.inProgress[path] = true
		defer delete(h.inProgress, path)

		files, err := parsePkgFiles(h.fset, lp.Dir, lp.GoFiles)
		if err != nil {
			return nil, err
		}
		conf := types.Config{
			Importer:    h,
			FakeImportC: true,
		}
		pkg, err := conf.Check(path, h.fset, files, nil)
		if err != nil {
			return nil, fmt.Errorf("type-check local import %s: %w", path, err)
		}
		h.localCache[path] = pkg
		return pkg, nil
	}
	// Prefer a single gc export importer across stdlib and third-party modules
	// so package identity (e.g. context.Context, *sql.DB) never splits.
	if h.gcImp != nil {
		if _, ok := h.exports[path]; ok {
			return h.gcImp.Import(path)
		}
		if path == "unsafe" {
			return types.Unsafe, nil
		}
	}
	return h.stdImp.Import(path)
}

func parsePkgFiles(fset *token.FileSet, dir string, names []string) ([]*ast.File, error) {
	files := make([]*ast.File, 0, len(names))
	for _, name := range names {
		full := filepath.Join(dir, name)
		f, err := parser.ParseFile(fset, full, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", full, err)
		}
		files = append(files, f)
	}
	return files, nil
}

func listModulePackagesAndExports(t *testing.T, root string) (map[string]listedPkg, map[string]string, []listedPkg) {
	t.Helper()
	args := []string{"list", "-export", "-test", "-deps", "-json"}
	for _, sub := range []string{"cmd", "internal"} {
		dir := filepath.Join(root, sub)
		if _, err := os.Stat(dir); err == nil {
			args = append(args, "./"+sub+"/...")
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stat %s: %v", dir, err)
		}
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go %s failed: %v\nstderr: %s", strings.Join(args, " "), err, stderr.String())
	}

	localPkgs := make(map[string]listedPkg)
	exports := make(map[string]string)
	var scanPkgs []listedPkg

	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var lp listedPkg
		if derr := dec.Decode(&lp); errors.Is(derr, io.EOF) {
			break
		} else if derr != nil {
			t.Fatalf("decode go list json: %v", derr)
		}
		if lp.Export != "" && !strings.Contains(lp.ImportPath, " ") && !strings.HasSuffix(lp.ImportPath, ".test") {
			exports[lp.ImportPath] = lp.Export
		}
		if !strings.HasPrefix(lp.ImportPath, repoModulePrefix) {
			continue
		}
		if lp.ForTest != "" || strings.Contains(lp.ImportPath, " ") || strings.HasSuffix(lp.ImportPath, ".test") {
			continue
		}
		localPkgs[lp.ImportPath] = lp
		scanPkgs = append(scanPkgs, lp)
	}
	sort.Slice(scanPkgs, func(i, j int) bool {
		return scanPkgs[i].ImportPath < scanPkgs[j].ImportPath
	})
	return localPkgs, exports, scanPkgs
}

func isOrImplementsError(t types.Type) bool {
	if t == nil {
		return false
	}
	return types.Implements(t, errorIface)
}

func hasRowsErrSignature(t types.Type) bool {
	if t == nil {
		return false
	}
	obj, _, _ := types.LookupFieldOrMethod(t, true, nil, "Err")
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Params().Len() != 0 || sig.Results().Len() != 1 {
		return false
	}
	return isOrImplementsError(sig.Results().At(0).Type())
}

func isBlankIdent(expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == "_"
}

func isBlankIdentNode(ident *ast.Ident) bool {
	return ident != nil && ident.Name == "_"
}

func formatLabel(root string, pos token.Position) string {
	if root == "" {
		return filepath.ToSlash(pos.Filename)
	}
	rel, err := filepath.Rel(root, pos.Filename)
	if err != nil {
		return filepath.ToSlash(pos.Filename)
	}
	return filepath.ToSlash(rel)
}

func checkDiscardedCallExpr(
	fset *token.FileSet,
	info *types.Info,
	root string,
	pos token.Pos,
	lhsBlank []bool,
	rhs ast.Expr,
	flagAllBlank bool,
) []string {
	unp := ast.Unparen(rhs)
	call, ok := unp.(*ast.CallExpr)
	if !ok {
		return nil
	}
	tv, ok := info.Types[unp]
	if !ok || tv.Type == nil {
		return nil
	}
	callName := types.ExprString(call.Fun)
	p := fset.Position(pos)
	loc := formatLabel(root, p)

	var findings []string
	allBlank := len(lhsBlank) > 0
	for _, b := range lhsBlank {
		if !b {
			allBlank = false
			break
		}
	}

	if tuple, isTuple := tv.Type.(*types.Tuple); isTuple {
		foundErrSlot := false
		for i := 0; i < len(lhsBlank) && i < tuple.Len(); i++ {
			if lhsBlank[i] && isOrImplementsError(tuple.At(i).Type()) {
				findings = append(findings, fmt.Sprintf("%s:%d: error return slot %d of %s discarded into blank identifier", loc, p.Line, i, callName))
				foundErrSlot = true
			}
		}
		if flagAllBlank && allBlank && !foundErrSlot {
			findings = append(findings, fmt.Sprintf("%s:%d: call result of %s discarded into blank identifier", loc, p.Line, callName))
		}
		return findings
	}

	if len(lhsBlank) == 1 && lhsBlank[0] {
		if isOrImplementsError(tv.Type) {
			findings = append(findings, fmt.Sprintf("%s:%d: error return of %s discarded into blank identifier", loc, p.Line, callName))
			return findings
		}
		if flagAllBlank {
			findings = append(findings, fmt.Sprintf("%s:%d: call result of %s discarded into blank identifier", loc, p.Line, callName))
		}
	}
	return findings
}

func analyzeSwallowedErrorsTyped(
	fset *token.FileSet,
	info *types.Info,
	files []*ast.File,
	root string,
	checkRowsErr bool,
) []string {
	var findings []string

	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				if len(stmt.Rhs) == 1 {
					blanks := make([]bool, len(stmt.Lhs))
					for i, lhs := range stmt.Lhs {
						blanks[i] = isBlankIdent(lhs)
					}
					findings = append(findings, checkDiscardedCallExpr(fset, info, root, stmt.Pos(), blanks, stmt.Rhs[0], true)...)
				} else if len(stmt.Rhs) == len(stmt.Lhs) {
					for i := range stmt.Lhs {
						if isBlankIdent(stmt.Lhs[i]) {
							findings = append(findings, checkDiscardedCallExpr(fset, info, root, stmt.Lhs[i].Pos(), []bool{true}, stmt.Rhs[i], true)...)
						}
					}
				}
			case *ast.ValueSpec:
				if len(stmt.Values) == 1 && len(stmt.Names) >= 1 {
					blanks := make([]bool, len(stmt.Names))
					for i, name := range stmt.Names {
						blanks[i] = isBlankIdentNode(name)
					}
					findings = append(findings, checkDiscardedCallExpr(fset, info, root, stmt.Pos(), blanks, stmt.Values[0], false)...)
				} else if len(stmt.Values) == len(stmt.Names) {
					for i := range stmt.Names {
						if isBlankIdentNode(stmt.Names[i]) {
							findings = append(findings, checkDiscardedCallExpr(fset, info, root, stmt.Names[i].Pos(), []bool{true}, stmt.Values[i], false)...)
						}
					}
				}
			}
			return true
		})

		if !checkRowsErr {
			continue
		}

		ast.Inspect(file, func(n ast.Node) bool {
			var body *ast.BlockStmt
			var label string
			switch fn := n.(type) {
			case *ast.FuncDecl:
				body = fn.Body
				label = fn.Name.Name
			case *ast.FuncLit:
				body = fn.Body
				label = "func literal"
			default:
				return true
			}
			if body == nil {
				return true
			}

			type recvKey struct {
				obj  types.Object
				name string
			}
			nextCount := make(map[recvKey]int)
			errCount := make(map[recvKey]int)
			var seenKeys []recvKey
			seenSet := make(map[recvKey]bool)

			ast.Inspect(body, func(inner ast.Node) bool {
				// Do not cross into nested function literals.
				if inner != body {
					if _, isLit := inner.(*ast.FuncLit); isLit {
						return false
					}
				}
				call, ok := inner.(*ast.CallExpr)
				if !ok || len(call.Args) != 0 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if sel.Sel.Name != "Next" && sel.Sel.Name != "Err" {
					return true
				}
				recvTV, ok := info.Types[sel.X]
				if !ok || !hasRowsErrSignature(recvTV.Type) {
					return true
				}
				var key recvKey
				if ident, isIdent := sel.X.(*ast.Ident); isIdent {
					key = recvKey{obj: info.Uses[ident], name: ident.Name}
				} else {
					key = recvKey{name: types.ExprString(sel.X)}
				}
				if sel.Sel.Name == "Next" {
					nextCount[key]++
					if !seenSet[key] {
						seenSet[key] = true
						seenKeys = append(seenKeys, key)
					}
				} else {
					errCount[key]++
				}
				return true
			})

			for _, k := range seenKeys {
				nc := nextCount[k]
				ec := errCount[k]
				if ec < nc {
					pos := fset.Position(body.Pos())
					loc := formatLabel(root, pos)
					findings = append(findings, fmt.Sprintf(
						"%s:%d: %s calls %s.Next() %d time(s) but %s.Err() only %d time(s)",
						loc, pos.Line, label, k.name, nc, k.name, ec,
					))
				}
			}
			return true
		})
	}
	return findings
}

func analyzeSwallowedErrorsSource(filename, src string, checkRowsErr bool) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: parse error: %w", filename, err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	conf := types.Config{
		Importer:    importer.Default(),
		FakeImportC: true,
	}
	if _, err := conf.Check("selftest", fset, []*ast.File{file}, info); err != nil {
		return nil, fmt.Errorf("%s: type-check error: %w", filename, err)
	}
	return analyzeSwallowedErrorsTyped(fset, info, []*ast.File{file}, "", checkRowsErr), nil
}

func TestNoSwallowedErrorsAST(t *testing.T) {
	// Self-test proves go/types analyzer catches discarded error returns in AssignStmt and ValueSpec,
	// catches multiple rows.Next() loops with fewer rows.Err() checks, and allows discarding non-error values.
	badSnippets := []struct {
		name         string
		src          string
		checkRowsErr bool
		wantSubstr   string
	}{
		{
			name:       "close discarded",
			src:        "package p\nfunc g(f interface{ Close() error }) { _ = f.Close() }\n",
			wantSubstr: "error return of f.Close discarded",
		},
		{
			name:       "json unmarshal discarded",
			src:        "package p\nimport \"encoding/json\"\nfunc g(b []byte, v any) { _ = json.Unmarshal(b, v) }\n",
			wantSubstr: "error return of json.Unmarshal discarded",
		},
		{
			name:       "multi blank discarded",
			src:        "package p\nfunc f() (int, error) { return 0, nil }\nfunc g() { _, _ = f() }\n",
			wantSubstr: "error return slot 1 of f discarded",
		},
		{
			name:       "trailing error blank on Write",
			src:        "package p\nfunc g(w interface{ Write([]byte) (int, error) }) { _, _ = w.Write(nil) }\n",
			wantSubstr: "error return slot 1 of w.Write discarded",
		},
		{
			name:       "os.Open error discarded",
			src:        "package p\nimport \"os\"\nfunc g() any { f, _ := os.Open(\"x\"); return f }\n",
			wantSubstr: "error return slot 1 of os.Open discarded",
		},
		{
			name:       "local error fn discarded",
			src:        "package p\nfunc localErr() (int, error) { return 1, nil }\nfunc g() int { v, _ := localErr(); return v }\n",
			wantSubstr: "error return slot 1 of localErr discarded",
		},
		{
			name:       "var blank Close discarded",
			src:        "package p\nfunc g(f interface{ Close() error }) { var _ = f.Close() }\n",
			wantSubstr: "error return of f.Close discarded",
		},
		{
			name:         "rows.Next without rows.Err",
			src:          "package p\nfunc g(rows interface{ Next() bool; Err() error }) { for rows.Next() {} }\n",
			checkRowsErr: true,
			wantSubstr:   "rows.Err()",
		},
		{
			name: "double rows.Next with single rows.Err",
			src: `package p
func g(rows interface{ Next() bool; Err() error }) error {
	for rows.Next() {}
	if err := rows.Err(); err != nil {
		return err
	}
	for rows.Next() {}
	return nil
}
`,
			checkRowsErr: true,
			wantSubstr:   "rows.Next() 2 time(s) but rows.Err() only 1 time(s)",
		},
	}
	for _, tc := range badSnippets {
		t.Run("selftest/"+tc.name, func(t *testing.T) {
			hits, err := analyzeSwallowedErrorsSource("bad.go", tc.src, tc.checkRowsErr)
			if err != nil {
				t.Fatalf("unexpected analyzer error: %v", err)
			}
			if len(hits) == 0 {
				t.Fatalf("expected analyzer to flag %s, got 0 findings", tc.name)
			}
			if !strings.Contains(hits[0], tc.wantSubstr) {
				t.Fatalf("finding %q missing %q", hits[0], tc.wantSubstr)
			}
		})
	}

	goodSnippets := []struct {
		name         string
		src          string
		checkRowsErr bool
	}{
		{
			name: "non-error first slot ignored",
			src:  "package p\nfunc f() (int, error) { return 1, nil }\nfunc g() error { _, err := f(); return err }\n",
		},
		{
			name: "strings.Cut non-error blanks allowed",
			src:  "package p\nimport \"strings\"\nfunc g() string { a, _, _ := strings.Cut(\"a:b\", \":\"); return a }\n",
		},
		{
			name: "double rows.Next with double rows.Err",
			src: `package p
func g(rows interface{ Next() bool; Err() error }) error {
	for rows.Next() {}
	if err := rows.Err(); err != nil {
		return err
	}
	for rows.Next() {}
	return rows.Err()
}
`,
			checkRowsErr: true,
		},
	}
	for _, tc := range goodSnippets {
		t.Run("selftest/good/"+tc.name, func(t *testing.T) {
			hits, err := analyzeSwallowedErrorsSource("good.go", tc.src, tc.checkRowsErr)
			if err != nil {
				t.Fatalf("unexpected analyzer error: %v", err)
			}
			if len(hits) != 0 {
				t.Fatalf("analyzer false-flagged valid snippet %s: %v", tc.name, hits)
			}
		})
	}

	// Type-check and scan all packages under cmd/ (when present) and internal/.
	root := repoRootDir(t)
	localPkgs, exports, scanPkgs := listModulePackagesAndExports(t, root)
	if len(scanPkgs) == 0 {
		t.Fatal("go list returned 0 packages to scan")
	}

	fset := token.NewFileSet()
	imp := newHybridImporter(fset, localPkgs, exports)
	var allFindings []string

	for _, lp := range scanPkgs {
		relDir, err := filepath.Rel(root, lp.Dir)
		if err != nil {
			t.Fatalf("rel %s: %v", lp.Dir, err)
		}
		relSlash := filepath.ToSlash(relDir)
		checkRows := relSlash == "internal/db" || strings.HasPrefix(relSlash, "internal/db/") ||
			relSlash == "internal/migrate" || strings.HasPrefix(relSlash, "internal/migrate/")

		inPkgNames := append(append([]string(nil), lp.GoFiles...), lp.TestGoFiles...)
		if len(inPkgNames) > 0 {
			files, err := parsePkgFiles(fset, lp.Dir, inPkgNames)
			if err != nil {
				t.Fatalf("parse package %s: %v", lp.ImportPath, err)
			}
			info := &types.Info{
				Types:      make(map[ast.Expr]types.TypeAndValue),
				Uses:       make(map[*ast.Ident]types.Object),
				Selections: make(map[*ast.SelectorExpr]*types.Selection),
			}
			conf := types.Config{
				Importer:    imp,
				FakeImportC: true,
			}
			if _, err := conf.Check(lp.ImportPath, fset, files, info); err != nil {
				t.Fatalf("type-check %s: %v", lp.ImportPath, err)
			}
			allFindings = append(allFindings, analyzeSwallowedErrorsTyped(fset, info, files, root, checkRows)...)
		}

		if len(lp.XTestGoFiles) > 0 {
			files, err := parsePkgFiles(fset, lp.Dir, lp.XTestGoFiles)
			if err != nil {
				t.Fatalf("parse xtest %s: %v", lp.ImportPath, err)
			}
			info := &types.Info{
				Types:      make(map[ast.Expr]types.TypeAndValue),
				Uses:       make(map[*ast.Ident]types.Object),
				Selections: make(map[*ast.SelectorExpr]*types.Selection),
			}
			conf := types.Config{
				Importer:    imp,
				FakeImportC: true,
			}
			if _, err := conf.Check(lp.ImportPath+"_test", fset, files, info); err != nil {
				t.Fatalf("type-check %s_test: %v", lp.ImportPath, err)
			}
			allFindings = append(allFindings, analyzeSwallowedErrorsTyped(fset, info, files, root, checkRows)...)
		}
	}

	if len(allFindings) > 0 {
		t.Fatalf("swallowed errors detected:\n%s", strings.Join(allFindings, "\n"))
	}
}

var partIIBannedTokens = []string{
	"attos",
	"attopad",
	"attodesk",
	"attofort",
	"attodao",
	"pale-flint",
	"hypermonitor",
	"/var/lib/hermes",
	"hermes",
	"1600x1068",
	"gemini-4-",
	"claude-opus-",
}

func scanPartIContent(relSlash, content string) []string {
	var findings []string
	lines := strings.Split(content, "\n")
	// For Go files, blank out only our exact Go module import prefix in import statements
	// so `github.com/AttODao/ace-lab/internal/...` does not trip the `attodao` text check.
	isGo := strings.HasSuffix(relSlash, ".go")
	importLines := make(map[int]bool)
	if isGo {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, relSlash, content, 0)
		if err == nil {
			for _, imp := range file.Imports {
				if imp.Path != nil && strings.HasPrefix(imp.Path.Value, `"github.com/AttODao/ace-lab/`) {
					importLines[fset.Position(imp.Path.Pos()).Line] = true
				}
			}
		}
	}

	for idx, rawLine := range lines {
		lineNo := idx + 1
		checkLine := rawLine
		if importLines[lineNo] {
			checkLine = strings.Replace(checkLine, "github.com/AttODao/ace-lab/", "MODULE/", 1)
		}
		lower := strings.ToLower(checkLine)
		for _, tok := range partIIBannedTokens {
			if !strings.Contains(lower, tok) {
				continue
			}
			if tok == "hermes" {
				// Narrow whitelist per design.md §1.3 & test-plan.md §2.7.
				if strings.Contains(lower, "/var/lib/hermes") {
					findings = append(findings, fmt.Sprintf("%s:%d: forbidden token %q", relSlash, lineNo, "/var/lib/hermes"))
					continue
				}
				if strings.HasPrefix(relSlash, "internal/migrate/") {
					continue
				}
				if strings.HasPrefix(relSlash, "cmd/ace-lab/") && strings.Contains(lower, "import-hermes") {
					continue
				}
				if strings.HasPrefix(relSlash, "internal/server/") && strings.Contains(lower, `"can_update_hermes"`) {
					continue
				}
			}
			findings = append(findings, fmt.Sprintf("%s:%d: forbidden Part II token %q", relSlash, lineNo, tok))
		}
	}
	return findings
}

func TestPartIZeroPartIILeakageASTAndTextScan(t *testing.T) {
	// Self-test proves detection and exact narrow whitelist behavior.
	if hits := scanPartIContent("internal/config/sample.go", "package config\nvar x = \"attos\"\n"); len(hits) == 0 {
		t.Fatal("expected self-test to flag attos")
	}
	if hits := scanPartIContent("internal/server/status.go", "package server\nvar k = \"hermes\"\n"); len(hits) == 0 {
		t.Fatal("expected self-test to flag generic hermes in internal/server/")
	}
	if hits := scanPartIContent("internal/server/status.go", "package server\ntype S struct { CanUpdate bool `json:\"can_update_hermes\"` }\n"); len(hits) != 0 {
		t.Fatalf("expected can_update_hermes whitelist to pass, got %v", hits)
	}
	if hits := scanPartIContent("internal/migrate/import.go", "package migrate\nconst p = \"/var/lib/hermes\"\n"); len(hits) == 0 {
		t.Fatal("expected /var/lib/hermes to be banned even inside internal/migrate/")
	}
	if hits := scanPartIContent("internal/config/x.go", "package config\nimport \"github.com/AttODao/ace-lab/internal/glob\"\n"); len(hits) != 0 {
		t.Fatalf("expected module import prefix to be excluded, got %v", hits)
	}
	if hits := scanPartIContent("internal/config/x.go", "package config\n// AttODao\n"); len(hits) == 0 {
		t.Fatal("expected AttODao in comment to be flagged")
	}

	root := repoRootDir(t)
	var allFindings []string
	for _, sub := range []string{"cmd", "internal", "examples"} {
		dir := filepath.Join(root, sub)
		if _, err := os.Stat(dir); err != nil {
			if sub == "cmd" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("stat %s: %v", dir, err)
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			if (sub == "cmd" || sub == "internal") && strings.HasSuffix(path, "_test.go") {
				return nil
			}
			data, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return rerr
			}
			allFindings = append(allFindings, scanPartIContent(filepath.ToSlash(rel), string(data))...)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if len(allFindings) > 0 {
		t.Fatalf("Part II leakage detected in Part I:\n%s", strings.Join(allFindings, "\n"))
	}
}
