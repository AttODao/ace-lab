package mcp

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	// outlineMaxSignatureRunes caps one rendered declaration signature so an outline stays compact.
	outlineMaxSignatureRunes = 200
	// outlineMaxEntries caps the number of structural entries emitted for a single file.
	outlineMaxEntries = 400
	// outlineMaxConstNames caps how many const/var names are listed for one declaration block.
	outlineMaxConstNames = 8
)

// contentLineCount reports the 1-based line count of content using the same convention as the
// edit package (a trailing newline terminates the final line instead of adding an empty one).
func contentLineCount(content string) int {
	if content == "" {
		return 0
	}
	n := strings.Count(content, "\n")
	if !strings.HasSuffix(content, "\n") {
		n++
	}
	return n
}

// buildOutline renders a compact structural index for displayPath. Go files are indexed with
// go/parser + go/ast, Markdown files list their headings, and every other UTF-8 text file lists
// top-level symbol or section lines. Each entry carries an exact 1-based "start..end" line range.
func buildOutline(displayPath, content string) (string, error) {
	ext := strings.ToLower(filepath.Ext(displayPath))
	if ext == ".go" {
		return buildGoOutline(displayPath, content)
	}
	var entries []string
	if ext == ".md" || ext == ".markdown" {
		entries = markdownOutlineEntries(content)
	} else {
		entries = genericOutlineEntries(content)
	}
	return formatOutline(displayPath, contentLineCount(content), entries), nil
}

func formatOutline(displayPath string, totalLines int, entries []string) string {
	header := fmt.Sprintf("outline %s: lines=%d", displayPath, totalLines)
	if len(entries) == 0 {
		return header + "\n(no structural symbols)"
	}
	out := make([]string, 0, len(entries)+1)
	out = append(out, header)
	out = append(out, entries...)
	return strings.Join(out, "\n")
}

func buildGoOutline(displayPath, content string) (string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, displayPath, content, parser.SkipObjectResolution)
	if err != nil {
		return "", fmt.Errorf("ace_read: outline parse failed for %q: %v", displayPath, err)
	}
	entries := make([]string, 0, len(file.Decls))
	for _, decl := range file.Decls {
		if len(entries) >= outlineMaxEntries {
			break
		}
		startLine := fset.Position(decl.Pos()).Line
		endLine := fset.Position(decl.End()).Line
		switch d := decl.(type) {
		case *ast.FuncDecl:
			entries = append(entries, fmt.Sprintf("%d..%d %s", startLine, endLine,
				truncateOutlineSignature(goFuncSignature(fset, d))))
		case *ast.GenDecl:
			entries = append(entries, goGenDeclEntries(fset, d, startLine, endLine)...)
		}
	}
	header := fmt.Sprintf("outline %s: package %s, imports=%d, lines=%d",
		displayPath, file.Name.Name, len(file.Imports), contentLineCount(content))
	if len(entries) == 0 {
		return header + "\n(no structural symbols)", nil
	}
	out := make([]string, 0, len(entries)+1)
	out = append(out, header)
	out = append(out, entries...)
	return strings.Join(out, "\n"), nil
}

// goFuncSignature renders "func [receiver] Name(params) results" for a top-level func or method.
func goFuncSignature(fset *token.FileSet, fn *ast.FuncDecl) string {
	var buf bytes.Buffer
	buf.WriteString("func ")
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		buf.WriteByte('(')
		if err := printer.Fprint(&buf, fset, fn.Recv.List[0].Type); err != nil {
			return "func " + fn.Name.Name
		}
		buf.WriteString(") ")
	}
	buf.WriteString(fn.Name.Name)
	var sig bytes.Buffer
	if err := printer.Fprint(&sig, fset, fn.Type); err != nil {
		return collapseOutlineSpace(buf.String())
	}
	buf.WriteString(strings.TrimPrefix(sig.String(), "func"))
	return collapseOutlineSpace(buf.String())
}

func goGenDeclEntries(fset *token.FileSet, d *ast.GenDecl, startLine, endLine int) []string {
	switch d.Tok {
	case token.TYPE:
		entries := make([]string, 0, len(d.Specs))
		for _, spec := range d.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			sLine := fset.Position(ts.Pos()).Line
			eLine := fset.Position(ts.End()).Line
			entries = append(entries, fmt.Sprintf("%d..%d %s", sLine, eLine,
				truncateOutlineSignature(goTypeSignature(fset, ts))))
		}
		return entries
	case token.CONST, token.VAR:
		names := make([]string, 0, len(d.Specs))
		for _, spec := range d.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, n := range vs.Names {
				names = append(names, n.Name)
			}
		}
		if len(names) == 0 {
			return nil
		}
		label := strings.Join(names, ", ")
		if len(names) > outlineMaxConstNames {
			label = strings.Join(names[:outlineMaxConstNames], ", ") + ", ..."
		}
		keyword := "const"
		if d.Tok == token.VAR {
			keyword = "var"
		}
		return []string{fmt.Sprintf("%d..%d %s %s", startLine, endLine, keyword,
			truncateOutlineSignature(label))}
	}
	return nil
}

func goTypeSignature(fset *token.FileSet, ts *ast.TypeSpec) string {
	var buf bytes.Buffer
	buf.WriteString("type ")
	buf.WriteString(ts.Name.Name)
	if ts.TypeParams != nil {
		if err := printer.Fprint(&buf, fset, ts.TypeParams); err != nil {
			return buf.String()
		}
	}
	if ts.Assign.IsValid() {
		buf.WriteString(" = ")
		if err := printer.Fprint(&buf, fset, ts.Type); err != nil {
			return buf.String()
		}
		return collapseOutlineSpace(buf.String())
	}
	switch ts.Type.(type) {
	case *ast.StructType:
		buf.WriteString(" struct")
	case *ast.InterfaceType:
		buf.WriteString(" interface")
	default:
		buf.WriteByte(' ')
		if err := printer.Fprint(&buf, fset, ts.Type); err != nil {
			return buf.String()
		}
	}
	return collapseOutlineSpace(buf.String())
}

func markdownOutlineEntries(content string) []string {
	lines := strings.Split(content, "\n")
	entries := make([]string, 0, 16)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !isMarkdownHeading(trimmed) {
			continue
		}
		entries = append(entries, fmt.Sprintf("%d..%d %s", i+1, i+1, truncateOutlineSignature(trimmed)))
		if len(entries) >= outlineMaxEntries {
			break
		}
	}
	return entries
}

func isMarkdownHeading(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "#") {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == '#' {
		n++
	}
	if n > 6 {
		return false
	}
	rest := trimmed[n:]
	if rest == "" {
		return true
	}
	return rest[0] == ' ' || rest[0] == '\t'
}

func genericOutlineEntries(content string) []string {
	lines := strings.Split(content, "\n")
	entries := make([]string, 0, 32)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || !isGenericSymbolLine(trimmed) {
			continue
		}
		entries = append(entries, fmt.Sprintf("%d..%d %s", i+1, i+1, truncateOutlineSignature(trimmed)))
		if len(entries) >= outlineMaxEntries {
			break
		}
	}
	return entries
}

// isGenericSymbolLine recognizes top-level symbol or section lines in non-Go text files:
// function/class/export declarations, INI/TOML "[section]" headers, SQL "CREATE TABLE" and
// CSS-like selector lines that open a block.
func isGenericSymbolLine(trimmed string) bool {
	switch {
	case strings.HasPrefix(trimmed, "function "),
		strings.HasPrefix(trimmed, "async function "),
		strings.HasPrefix(trimmed, "export "),
		strings.HasPrefix(trimmed, "class "),
		strings.HasPrefix(trimmed, "def "):
		return true
	case strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") && len(trimmed) > 2:
		return true
	case strings.HasPrefix(strings.ToUpper(trimmed), "CREATE TABLE"):
		return true
	case strings.HasSuffix(trimmed, "{") && !strings.ContainsAny(trimmed, ";\"=") && !strings.HasPrefix(trimmed, "/*"):
		return true
	}
	return false
}

func collapseOutlineSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateOutlineSignature(sig string) string {
	if utf8.RuneCountInString(sig) <= outlineMaxSignatureRunes {
		return sig
	}
	runes := []rune(sig)
	return string(runes[:outlineMaxSignatureRunes]) + "..."
}
