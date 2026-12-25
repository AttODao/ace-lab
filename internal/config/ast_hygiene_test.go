package config

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func repoRootDir(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
}

var fallibleDiscardedMethods = map[string]bool{
	"Close":        true,
	"Flush":        true,
	"Sync":         true,
	"Write":        true,
	"WriteString":  true,
	"Remove":       true,
	"RemoveAll":    true,
	"Rename":       true,
	"Link":         true,
	"MkdirAll":     true,
	"Chmod":        true,
	"Unmarshal":    true,
	"Marshal":      true,
	"Encode":       true,
	"Decode":       true,
	"Exec":         true,
	"ExecContext":  true,
	"Query":        true,
	"QueryContext": true,
	"Scan":         true,
	"Commit":       true,
	"Rollback":     true,
}

func analyzeSwallowedErrorsSource(filename, src string, checkRowsErr bool) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return []string{fmt.Sprintf("%s: parse error: %v", filename, err)}
	}
	var findings []string

	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			return true
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}

		allBlank := len(assign.Lhs) > 0
		for _, lhs := range assign.Lhs {
			ident, isIdent := lhs.(*ast.Ident)
			if !isIdent || ident.Name != "_" {
				allBlank = false
				break
			}
		}
		pos := fset.Position(assign.Pos())
		if allBlank {
			findings = append(findings, fmt.Sprintf("%s:%d: call result discarded into blank identifier", pos.Filename, pos.Line))
			return true
		}

		// Also reject discarding the trailing error slot on known fallible methods/functions (e.g., n, _ := f.Write(...)).
		if lastIdent, ok := assign.Lhs[len(assign.Lhs)-1].(*ast.Ident); ok && lastIdent.Name == "_" {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && fallibleDiscardedMethods[sel.Sel.Name] {
				findings = append(findings, fmt.Sprintf("%s:%d: error return of %s discarded into blank identifier", pos.Filename, pos.Line, sel.Sel.Name))
			}
		}
		return true
	})

	if checkRowsErr {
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
			var nextRecv []string
			hasErrCall := make(map[string]bool)
			ast.Inspect(body, func(inner ast.Node) bool {
				// Do not cross into nested function literals.
				if inner != body {
					if _, isLit := inner.(*ast.FuncLit); isLit {
						return false
					}
				}
				call, ok := inner.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				recvIdent, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				if sel.Sel.Name == "Next" && len(call.Args) == 0 {
					nextRecv = append(nextRecv, recvIdent.Name)
				}
				if sel.Sel.Name == "Err" && len(call.Args) == 0 {
					hasErrCall[recvIdent.Name] = true
				}
				return true
			})
			for _, recv := range nextRecv {
				if !hasErrCall[recv] {
					pos := fset.Position(body.Pos())
					findings = append(findings, fmt.Sprintf("%s:%d: %s iterates %s.Next() without calling %s.Err()", pos.Filename, pos.Line, label, recv, recv))
				}
			}
			return true
		})
	}
	return findings
}

func TestNoSwallowedErrorsAST(t *testing.T) {
	// Self-test proves analyzer catches bad snippets and does not false-flag `_, err := fn()`.
	badSnippets := []struct {
		name         string
		src          string
		checkRowsErr bool
		wantSubstr   string
	}{
		{
			name:       "close discarded",
			src:        "package p\nfunc g(f interface{ Close() error }) { _ = f.Close() }\n",
			wantSubstr: "blank identifier",
		},
		{
			name:       "json unmarshal discarded",
			src:        "package p\nimport \"encoding/json\"\nfunc g(b []byte, v any) { _ = json.Unmarshal(b, v) }\n",
			wantSubstr: "blank identifier",
		},
		{
			name:       "multi blank discarded",
			src:        "package p\nfunc f() (int, error) { return 0, nil }\nfunc g() { _, _ = f() }\n",
			wantSubstr: "blank identifier",
		},
		{
			name:       "trailing error blank on Write",
			src:        "package p\nfunc g(w interface{ Write([]byte) (int, error) }) { _, _ = w.Write(nil) }\n",
			wantSubstr: "blank identifier",
		},
		{
			name:         "rows.Next without rows.Err",
			src:          "package p\nfunc g(rows interface{ Next() bool; Err() error }) { for rows.Next() {} }\n",
			checkRowsErr: true,
			wantSubstr:   "rows.Err()",
		},
	}
	for _, tc := range badSnippets {
		t.Run("selftest/"+tc.name, func(t *testing.T) {
			hits := analyzeSwallowedErrorsSource("bad.go", tc.src, tc.checkRowsErr)
			if len(hits) == 0 {
				t.Fatalf("expected analyzer to flag %s, got 0 findings", tc.name)
			}
			if !strings.Contains(hits[0], tc.wantSubstr) {
				t.Fatalf("finding %q missing %q", hits[0], tc.wantSubstr)
			}
		})
	}

	goodSnippet := "package p\nfunc f() (int, error) { return 1, nil }\nfunc g() error { _, err := f(); return err }\n"
	if hits := analyzeSwallowedErrorsSource("good.go", goodSnippet, true); len(hits) != 0 {
		t.Fatalf("analyzer false-flagged valid `_, err := f()`: %v", hits)
	}

	// Scan all Go files under cmd/ (when present) and internal/.
	root := repoRootDir(t)
	var allFindings []string
	for _, sub := range []string{"cmd", "internal"} {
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
			if d.IsDir() || !strings.HasSuffix(path, ".go") {
				return nil
			}
			srcBytes, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return rerr
			}
			relSlash := filepath.ToSlash(rel)
			checkRows := strings.HasPrefix(relSlash, "internal/db/") || strings.HasPrefix(relSlash, "internal/migrate/")
			allFindings = append(allFindings, analyzeSwallowedErrorsSource(relSlash, string(srcBytes), checkRows)...)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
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
