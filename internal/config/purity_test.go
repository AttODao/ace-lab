package config

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var partIIBannedTokens = []string{
	"attos",
	"attopad",
	"attodesk",
	"attofort",
	"attodao",
	"attobox",
	"attolap",
	"attotube",
	"erumaru",
	"headscale",
	"strata",
	"plamo",
	"routerplus",
	"forgejo-ops",
	"pale-flint",
	"hypermonitor",
	"/var/lib/hermes",
	"hermes",
	"1600x1068",
	"1600×1068",
	"gemini-4-",
	"gemini-helium-",
	"claude-opus-",
	"10.250.0.",
	"10.88.0.",
}

var importHermesBoundaryRe = regexp.MustCompile(`(^|[^a-z0-9_-])import-hermes($|[^a-z0-9_-])`)

func scrubImportHermes(s string) string {
	for {
		next := importHermesBoundaryRe.ReplaceAllString(s, "${1}${2}")
		if next == s {
			return next
		}
		s = next
	}
}

func isHermesAllowedInContext(relSlash, lower string, isASTLiteral bool) bool {
	// /var/lib/hermes is forbidden everywhere including internal/migrate/.
	if strings.Contains(lower, "/var/lib/hermes") {
		return false
	}
	if strings.HasPrefix(relSlash, "internal/migrate/") {
		return true
	}
	if relSlash == "cmd/ace-lab/main.go" {
		scrubbed := scrubImportHermes(lower)
		if !strings.Contains(scrubbed, "hermes") {
			return true
		}
	}
	if relSlash == "internal/server/server.go" {
		var scrubbed string
		if isASTLiteral {
			scrubbed = strings.ReplaceAll(lower, `json:"can_update_hermes"`, "")
		} else {
			scrubbed = strings.ReplaceAll(lower, "`json:\"can_update_hermes\"`", "")
		}
		if !strings.Contains(scrubbed, "hermes") {
			return true
		}
	}
	return false
}

func scanPartIPath(relSlash string) []string {
	var findings []string
	lowerPath := strings.ToLower(relSlash)
	for _, tok := range partIIBannedTokens {
		if !strings.Contains(lowerPath, tok) {
			continue
		}
		if tok == "hermes" && strings.HasPrefix(relSlash, "internal/migrate/") && !strings.Contains(lowerPath, "/var/lib/hermes") {
			continue
		}
		findings = append(findings, fmt.Sprintf("%s:0: forbidden Part II token %q in path", relSlash, tok))
	}
	return findings
}

func scanPartIBody(relSlash, content string) []string {
	var findings []string
	lines := strings.Split(content, "\n")
	// For Go files, blank out only our exact Go module import prefix inside import
	// statements so `github.com/AttODao/ace-lab/internal/...` does not trip `attodao`,
	// and walk *ast.BasicLit (token.STRING) nodes to catch escaped string literals.
	isGo := strings.HasSuffix(relSlash, ".go")
	importLines := make(map[int]bool)
	if isGo {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, relSlash, content, 0)
		if err != nil {
			findings = append(findings, fmt.Sprintf("%s:0: failed to parse Go file for Part I AST scan: %v", relSlash, err))
		} else {
			exemptImportLits := make(map[*ast.BasicLit]bool)
			for _, imp := range file.Imports {
				if imp.Path != nil && strings.HasPrefix(imp.Path.Value, `"github.com/AttODao/ace-lab/`) {
					importLines[fset.Position(imp.Path.Pos()).Line] = true
					exemptImportLits[imp.Path] = true
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING || exemptImportLits[lit] {
					return true
				}
				unquoted, uerr := strconv.Unquote(lit.Value)
				if uerr != nil {
					return true
				}
				lower := strings.ToLower(unquoted)
				lineNo := fset.Position(lit.Pos()).Line
				for _, tok := range partIIBannedTokens {
					if !strings.Contains(lower, tok) {
						continue
					}
					if tok == "hermes" && isHermesAllowedInContext(relSlash, lower, true) {
						continue
					}
					findings = append(findings, fmt.Sprintf("%s:%d: forbidden Part II token %q in AST string literal", relSlash, lineNo, tok))
				}
				return true
			})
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
				if isHermesAllowedInContext(relSlash, lower, false) {
					continue
				}
			}
			findings = append(findings, fmt.Sprintf("%s:%d: forbidden Part II token %q", relSlash, lineNo, tok))
		}
	}
	return findings
}

func scanPartIContent(relSlash, content string) []string {
	findings := scanPartIPath(relSlash)
	return append(findings, scanPartIBody(relSlash, content)...)
}

func TestPartIZeroPartIILeakageASTAndTextScan(t *testing.T) {
	// Self-tests prove detection and exact anti-evasion whitelist behavior.
	mustFlag := []struct {
		name    string
		rel     string
		content string
	}{
		{"attos", "internal/config/sample.go", "package config\nvar x = \"attos\"\n"},
		{"attopad", "examples/config.toml", "listen_addr = \"attopad\"\n"},
		{"attobox", "internal/config/sample.go", "package config\nvar h = \"attobox\"\n"},
		{"attolap", "internal/config/sample.go", "package config\nvar h = \"attolap\"\n"},
		{"attotube", "internal/config/sample.go", "package config\nvar h = \"attotube\"\n"},
		{"erumaru", "README.md", "Maintained by EruMaru\n"},
		{"headscale", "nix/module.nix", "# headscale endpoint\n"},
		{"strata", "internal/gate/exec.go", "package gate\n// strata-wake\n"},
		{"plamo", "examples/engines.toml", "command = \"plamo\"\n"},
		{"plamo-bridge", "examples/engines.toml", "command = \"plamo-bridge\"\n"},
		{"routerplus", "examples/engines.toml", "endpoint = \"https://api.routerplus.invalid/v1\"\n"},
		{"forgejo-ops", "examples/config.toml", "plugin = \"forgejo-ops\"\n"},
		{"malformed go fails closed", "internal/config/broken.go", "package config\nfunc (\n"},
		{"gemini-helium", "examples/routing.toml", "model = \"gemini-helium-pro\"\n"},
		{"tailnet ip 10.250.0", "examples/config.toml", "url = \"http://10.250.0.1:8080\"\n"},
		{"lan ip 10.88.0", "examples/config.toml", "url = \"http://10.88.0.5:8080\"\n"},
		{"viewport ascii x", "internal/web/static/app.css", ".x { width: 1600x1068; }\n"},
		{"viewport unicode times", "internal/web/static/app.css", "/* 1600×1068 */\n"},
		{"model pin", "internal/acp/x.go", "package acp\nvar m = \"gemini-4-neon\"\n"},
		{"opus pin", "examples/routing.toml", "model = \"claude-opus-5-5\"\n"},
		{"generic hermes in server", "internal/server/server.go", "package server\nvar k = \"hermes\"\n"},
		{"can_update_hermes in wrong server file", "internal/server/status.go", "package server\ntype S struct { CanUpdate bool `json:\"can_update_hermes\"` }\n"},
		{"stray hermes beside can_update_hermes", "internal/server/server.go", "package server\ntype S struct { CanUpdate bool `json:\"can_update_hermes\"` } // hermes\n"},
		{"stray hermes beside import-hermes", "cmd/ace-lab/main.go", "package main\n// import-hermes and hermes-flow\n"},
		{"import-hermes-flow boundary evasion", "cmd/ace-lab/main.go", "package main\nconst c = \"import-hermes-flow\"\n"},
		{"import-hermes in templates.go", "cmd/ace-lab/templates.go", "package main\nconst c = \"import-hermes\"\n"},
		{"var lib hermes in migrate", "internal/migrate/import.go", "package migrate\nconst p = \"/var/lib/hermes\"\n"},
		{"attodao in comment", "internal/config/x.go", "package config\n// AttODao\n"},
		{"escaped hex literal attos", "internal/config/x.go", "package config\nconst s = \"\\x61ttos\"\n"},
		{"escaped unicode literal hermes", "internal/config/x.go", "package config\nconst s = \"\\u0068ermes\"\n"},
		{"banned token in filename", "internal/config/attos_helper.go", "package config\nconst ok = true\n"},
	}
	for _, tc := range mustFlag {
		if hits := scanPartIContent(tc.rel, tc.content); len(hits) == 0 {
			t.Fatalf("self-test %q (%s): expected Part II token flag, got 0 findings", tc.name, tc.rel)
		}
	}

	mustPass := []struct {
		name    string
		rel     string
		content string
	}{
		{"can_update_hermes in server.go", "internal/server/server.go", "package server\ntype S struct { CanUpdate bool `json:\"can_update_hermes\"` }\n"},
		{"import-hermes dispatch in main.go", "cmd/ace-lab/main.go", "package main\nconst c = \"import-hermes\"\n"},
		{"legacy hermes in migrate", "internal/migrate/import.go", "package migrate\nconst a = \"hermes-archive.db\"\n"},
		{"module import prefix", "internal/config/x.go", "package config\nimport \"github.com/AttODao/ace-lab/internal/glob\"\n"},
	}
	for _, tc := range mustPass {
		if hits := scanPartIContent(tc.rel, tc.content); len(hits) != 0 {
			t.Fatalf("self-test %q (%s): unexpected findings: %v", tc.name, tc.rel, hits)
		}
	}

	root := repoRootDir(t)
	var allFindings []string
	for _, sub := range []string{"cmd", "internal", "examples", "nix", "docs/mock"} {
		dir := filepath.Join(root, sub)
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("stat required Part I dir %s: %v", dir, err)
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, rerr := filepath.Rel(root, path)
			if rerr != nil {
				return rerr
			}
			relSlash := filepath.ToSlash(rel)
			allFindings = append(allFindings, scanPartIPath(relSlash)...)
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
			allFindings = append(allFindings, scanPartIBody(relSlash, string(data))...)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	for _, singleFile := range []string{"flake.nix", "package.nix", "README.md"} {
		fp := filepath.Join(root, singleFile)
		data, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("read required Part I file %s: %v", fp, err)
		}
		allFindings = append(allFindings, scanPartIContent(singleFile, string(data))...)
	}
	if len(allFindings) > 0 {
		t.Fatalf("Part II leakage detected in Part I:\n%s", strings.Join(allFindings, "\n"))
	}
}
