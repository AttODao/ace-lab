package config

import (
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
	// For Go files, blank out only our exact Go module import prefix inside import
	// statements so `github.com/AttODao/ace-lab/internal/...` does not trip `attodao`.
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
				// Narrow 3-point whitelist per design.md §1.3 & test-plan.md §2.7.
				// /var/lib/hermes is forbidden everywhere including internal/migrate/.
				if strings.Contains(lower, "/var/lib/hermes") {
					findings = append(findings, fmt.Sprintf("%s:%d: forbidden token %q", relSlash, lineNo, "/var/lib/hermes"))
					continue
				}
				if strings.HasPrefix(relSlash, "internal/migrate/") {
					continue
				}
				if strings.HasPrefix(relSlash, "cmd/ace-lab/") {
					scrubbed := strings.ReplaceAll(lower, "import-hermes", "")
					if !strings.Contains(scrubbed, "hermes") {
						continue
					}
				}
				if strings.HasPrefix(relSlash, "internal/server/") {
					scrubbed := strings.ReplaceAll(lower, `"can_update_hermes"`, "")
					if !strings.Contains(scrubbed, "hermes") {
						continue
					}
				}
			}
			findings = append(findings, fmt.Sprintf("%s:%d: forbidden Part II token %q", relSlash, lineNo, tok))
		}
	}
	return findings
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
		{"viewport", "internal/web/static/app.css", ".x { width: 1600x1068; }\n"},
		{"model pin", "internal/acp/x.go", "package acp\nvar m = \"gemini-4-neon\"\n"},
		{"opus pin", "examples/routing.toml", "model = \"claude-opus-5-5\"\n"},
		{"generic hermes in server", "internal/server/status.go", "package server\nvar k = \"hermes\"\n"},
		{"stray hermes beside can_update_hermes", "internal/server/status.go", "package server\ntype S struct { CanUpdate bool `json:\"can_update_hermes\"` } // hermes\n"},
		{"stray hermes beside import-hermes", "cmd/ace-lab/main.go", "package main\n// import-hermes and hermes-flow\n"},
		{"var lib hermes in migrate", "internal/migrate/import.go", "package migrate\nconst p = \"/var/lib/hermes\"\n"},
		{"attodao in comment", "internal/config/x.go", "package config\n// AttODao\n"},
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
		{"can_update_hermes", "internal/server/status.go", "package server\ntype S struct { CanUpdate bool `json:\"can_update_hermes\"` }\n"},
		{"import-hermes dispatch", "cmd/ace-lab/main.go", "package main\nconst c = \"import-hermes\"\n"},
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
