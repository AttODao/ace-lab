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
	"unicode"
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
// go/parser + go/ast, Markdown files list their headings, supported source/config languages use
// deterministic Pure-Go structural extractors, and every other UTF-8 text file lists top-level
// symbol or section lines. Each entry carries an exact 1-based "start..end" line range.
func buildOutline(displayPath, content string) (string, error) {
	ext := strings.ToLower(filepath.Ext(displayPath))
	if ext == ".go" {
		return buildGoOutline(displayPath, content)
	}
	var entries []string
	switch ext {
	case ".md", ".markdown":
		entries = markdownOutlineEntries(content)
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		entries = jsTSOutlineEntries(content)
	case ".rs":
		entries = rustOutlineEntries(content)
	case ".py":
		entries = pythonOutlineEntries(content)
	case ".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".hh":
		entries = cppOutlineEntries(content)
	case ".nix":
		entries = nixOutlineEntries(content)
	case ".toml":
		entries = tomlOutlineEntries(content)
	case ".sql":
		entries = sqlOutlineEntries(content)
	default:
		entries = genericOutlineEntries(content)
	}
	if len(entries) > outlineMaxEntries {
		entries = entries[:outlineMaxEntries]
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

type outlineItem struct {
	start int
	end   int
	sig   string
}

func formatOutlineEntry(startLine, endLine int, sig string) string {
	if endLine < startLine {
		endLine = startLine
	}
	return fmt.Sprintf("%d..%d %s", startLine, endLine, truncateOutlineSignature(collapseOutlineSpace(sig)))
}

func splitOutlineLines(content string) []string {
	if content == "" {
		return nil
	}
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.TrimSuffix(content, "\n")
	return strings.Split(content, "\n")
}

type tokKind uint8

const (
	tokIdent tokKind = iota + 1
	tokString
	tokNumber
	tokPunct
)

type codeToken struct {
	kind     tokKind
	text     string
	line     int
	endLine  int
	startOff int
	endOff   int
}

// matchCloseToken returns the index of the matching closing delimiter for toks[openIdx],
// or len(toks)-1 if unbalanced.
func matchCloseToken(toks []codeToken, openIdx int, openText, closeText string) int {
	depth := 0
	for i := openIdx; i < len(toks); i++ {
		if toks[i].kind != tokPunct {
			continue
		}
		if toks[i].text == openText {
			depth++
		} else if toks[i].text == closeText {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	if len(toks) == 0 {
		return 0
	}
	return len(toks) - 1
}

// joinTokenSlice reconstructs a compact signature from source offsets across tokens[start:end],
// excluding comments by stitching original non-comment token slices with minimal spacing.
func joinTokenSlice(toks []codeToken, start, end int) string {
	if start >= end || start < 0 || end > len(toks) {
		return ""
	}
	var b strings.Builder
	for i := start; i < end; i++ {
		cur := toks[i].text
		if i > start {
			prev := toks[i-1].text
			if needsTokenSpace(prev, cur, toks[i-1].kind, toks[i].kind) {
				b.WriteByte(' ')
			}
		}
		b.WriteString(cur)
	}
	return collapseOutlineSpace(b.String())
}

func needsTokenSpace(prev, cur string, prevKind, curKind tokKind) bool {
	if cur == "," || cur == ";" || cur == ")" || cur == "]" || cur == "." || cur == "::" || cur == "!" {
		return false
	}
	if prev == "(" || prev == "[" || prev == "." || prev == "::" || prev == "@" || prev == "~" {
		return false
	}
	if cur == "(" && (prevKind == tokIdent || prev == ">" || prev == "]") {
		switch prev {
		case "return", "if", "for", "while", "switch", "catch", "function", "async", "export", "default", "const", "let", "var", "=>", "=", ":", ",", "&&", "||":
			return true
		default:
			return false
		}
	}
	if cur == ":" && (prevKind == tokIdent || prev == ")" || prev == "}" || prev == "]") {
		return false
	}
	if prev == "<" || cur == ">" {
		return false
	}
	if cur == "<" && prevKind == tokIdent && prev != "template" && prev != "operator" {
		return false
	}
	if prev == "*" && (curKind == tokIdent || cur == "*") {
		return false
	}
	if prev == "&" && (curKind == tokIdent || cur == "'") {
		return false
	}
	return true
}

func isASCIIIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isASCIIIdentCont(b byte) bool {
	return isASCIIIdentStart(b) || (b >= '0' && b <= '9')
}

func isUnicodeIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r)
}

func isUnicodeIdentCont(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// --- TypeScript / JavaScript outline extractor ---

func jsTSOutlineEntries(content string) []string {
	toks := lexJSTS(content)
	if len(toks) == 0 {
		return nil
	}
	entries := make([]string, 0, 32)
	walkJSTS(toks, 0, len(toks), false, &entries)
	return entries
}

func jsAllowsRegex(toks []codeToken) bool {
	if len(toks) == 0 {
		return true
	}
	prev := toks[len(toks)-1]
	if prev.kind == tokPunct {
		switch prev.text {
		case ")", "]", "}":
			return false
		default:
			return true
		}
	}
	if prev.kind == tokIdent {
		switch prev.text {
		case "return", "throw", "case", "in", "of", "typeof", "void", "delete", "await", "yield", "new", "else", "do":
			return true
		}
	}
	return false
}

func scanJSTemplate(src string, i, line int) (int, int) {
	i++
	for i < len(src) {
		ch := src[i]
		if ch == '\\' && i+1 < len(src) {
			if src[i+1] == '\n' {
				line++
			}
			i += 2
			continue
		}
		if ch == '\n' {
			line++
			i++
			continue
		}
		if ch == '`' {
			return i + 1, line
		}
		if ch == '$' && i+1 < len(src) && src[i+1] == '{' {
			i, line = scanJSTemplateExpr(src, i+2, line)
			continue
		}
		i++
	}
	return i, line
}

func scanJSTemplateExpr(src string, i, line int) (int, int) {
	depth := 1
	for i < len(src) && depth > 0 {
		ch := src[i]
		switch ch {
		case '\n':
			line++
			i++
		case '{':
			depth++
			i++
		case '}':
			depth--
			i++
		case '`':
			i, line = scanJSTemplate(src, i, line)
		case '\'', '"':
			q := ch
			i++
			for i < len(src) {
				if src[i] == '\\' && i+1 < len(src) {
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if src[i] == '\n' {
					line++
				}
				if src[i] == q {
					i++
					break
				}
				i++
			}
		case '/':
			if i+1 < len(src) && src[i+1] == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
			} else if i+1 < len(src) && src[i+1] == '*' {
				i += 2
				for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
					if src[i] == '\n' {
						line++
					}
					i++
				}
				if i+1 < len(src) {
					i += 2
				}
			} else {
				i++
			}
		default:
			i++
		}
	}
	return i, line
}

func lexJSTS(src string) []codeToken {
	toks := make([]codeToken, 0, len(src)/8)
	line := 1
	i := 0
	for i < len(src) {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' {
			i++
			continue
		}
		if ch == '\n' {
			line++
			i++
			continue
		}
		if ch == '/' {
			if i+1 < len(src) && src[i+1] == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				continue
			}
			if i+1 < len(src) && src[i+1] == '*' {
				i += 2
				for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
					if src[i] == '\n' {
						line++
					}
					i++
				}
				if i+1 < len(src) {
					i += 2
				} else {
					i = len(src)
				}
				continue
			}
			if jsAllowsRegex(toks) {
				startOff, startLine := i, line
				i++
				inClass := false
				for i < len(src) && src[i] != '\n' {
					if src[i] == '\\' && i+1 < len(src) {
						i += 2
						continue
					}
					if src[i] == '[' {
						inClass = true
					} else if src[i] == ']' {
						inClass = false
					} else if src[i] == '/' && !inClass {
						i++
						for i < len(src) && isASCIIIdentStart(src[i]) {
							i++
						}
						break
					}
					i++
				}
				toks = append(toks, codeToken{kind: tokString, text: src[startOff:i], line: startLine, endLine: line, startOff: startOff, endOff: i})
				continue
			}
		}
		if ch == '\'' || ch == '"' {
			startOff, startLine := i, line
			q := ch
			i++
			for i < len(src) {
				if src[i] == '\\' && i+1 < len(src) {
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if src[i] == '\n' {
					line++
					i++
					break
				}
				if src[i] == q {
					i++
					break
				}
				i++
			}
			toks = append(toks, codeToken{kind: tokString, text: src[startOff:i], line: startLine, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch == '`' {
			startOff, startLine := i, line
			i, line = scanJSTemplate(src, i, line)
			toks = append(toks, codeToken{kind: tokString, text: "`...`", line: startLine, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		r, size := utf8.DecodeRuneInString(src[i:])
		if isUnicodeIdentStart(r) || r == '$' || (r == '#' && i+1 < len(src) && isASCIIIdentStart(src[i+1])) {
			startOff := i
			i += size
			for i < len(src) {
				r2, sz2 := utf8.DecodeRuneInString(src[i:])
				if isUnicodeIdentCont(r2) || r2 == '$' {
					i += sz2
				} else {
					break
				}
			}
			toks = append(toks, codeToken{kind: tokIdent, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch >= '0' && ch <= '9' {
			startOff := i
			for i < len(src) && (isASCIIIdentCont(src[i]) || src[i] == '.') {
				i++
			}
			toks = append(toks, codeToken{kind: tokNumber, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch == '=' && i+1 < len(src) && src[i+1] == '>' {
			toks = append(toks, codeToken{kind: tokPunct, text: "=>", line: line, endLine: line, startOff: i, endOff: i + 2})
			i += 2
			continue
		}
		if ch == '.' && i+2 < len(src) && src[i+1] == '.' && src[i+2] == '.' {
			toks = append(toks, codeToken{kind: tokPunct, text: "...", line: line, endLine: line, startOff: i, endOff: i + 3})
			i += 3
			continue
		}
		toks = append(toks, codeToken{kind: tokPunct, text: src[i : i+1], line: line, endLine: line, startOff: i, endOff: i + 1})
		i++
	}
	return toks
}

func skipJSDecorators(toks []codeToken, i, end int) int {
	for i < end && toks[i].kind == tokPunct && toks[i].text == "@" {
		i++
		for i < end && toks[i].kind == tokIdent {
			i++
			if i < end && toks[i].kind == tokPunct && toks[i].text == "." {
				i++
				continue
			}
			break
		}
		if i < end && toks[i].kind == tokPunct && toks[i].text == "(" {
			i = matchCloseToken(toks, i, "(", ")") + 1
		}
	}
	return i
}

// scanJSStmtEnd finds the inclusive index of the end of a JS/TS statement starting at i,
// stopping at ';' at depth 0 or an ASI line boundary where a new statement begins.
func scanJSStmtEnd(toks []codeToken, i, end int) int {
	if i >= end {
		return end - 1
	}
	last := i
	for i < end {
		t := toks[i]
		if t.kind == tokPunct {
			switch t.text {
			case ";":
				return i
			case "{":
				i = matchCloseToken(toks, i, "{", "}")
				last = i
				if i+1 < end && toks[i+1].kind == tokPunct && toks[i+1].text == ";" {
					return i + 1
				}
				if i+1 < end && toks[i+1].line > toks[i].endLine && !jsContinuesLine(toks[i+1]) {
					return i
				}
				i++
				continue
			case "(":
				i = matchCloseToken(toks, i, "(", ")")
				last = i
				i++
				continue
			case "[":
				i = matchCloseToken(toks, i, "[", "]")
				last = i
				i++
				continue
			}
		}
		if i > last && t.line > toks[last].endLine && !jsContinuesFrom(toks[last]) && !jsContinuesLine(t) {
			return last
		}
		last = i
		i++
	}
	return last
}

func jsContinuesFrom(prev codeToken) bool {
	if prev.kind != tokPunct {
		return prev.text == "extends" || prev.text == "implements" || prev.text == "return"
	}
	switch prev.text {
	case "=", "=>", "|", "&", "?", ":", ",", "+", "-", "*", "/", ".", "<", "(", "[", "{":
		return true
	}
	return false
}

func jsContinuesLine(next codeToken) bool {
	if next.kind != tokPunct {
		return false
	}
	switch next.text {
	case "|", "&", "?", ":", ".", "=>", ",":
		return true
	}
	return false
}

func scanJSUntilBraceOrSemi(toks []codeToken, i, end int) (idx int, kind string) {
	angleDepth := 0
	for i < end {
		t := toks[i]
		if t.kind == tokPunct {
			switch t.text {
			case "(":
				i = matchCloseToken(toks, i, "(", ")") + 1
				continue
			case "[":
				i = matchCloseToken(toks, i, "[", "]") + 1
				continue
			case "<":
				angleDepth++
			case ">":
				if angleDepth > 0 {
					angleDepth--
				}
			case "{":
				if angleDepth == 0 {
					return i, "{"
				}
				i = matchCloseToken(toks, i, "{", "}") + 1
				continue
			case ";":
				if angleDepth == 0 {
					return i, ";"
				}
			}
		}
		i++
	}
	return -1, ""
}

func isJSControlKeyword(s string) bool {
	switch s {
	case "if", "for", "while", "switch", "catch", "else", "do", "try", "return", "throw", "new", "case", "break", "continue", "delete", "typeof", "void":
		return true
	}
	return false
}

// matchJSFuncOrArrowAfterEq inspects tokens starting right after '=' (at rhsIdx).
// If it is a function expression or arrow function, it returns (sigEnd, endTokIdx, true).
func matchJSFuncOrArrowAfterEq(toks []codeToken, rhsIdx, end int) (int, int, bool) {
	k := rhsIdx
	if k < end && toks[k].kind == tokIdent && toks[k].text == "async" {
		k++
	}
	if k >= end {
		return 0, 0, false
	}
	if toks[k].kind == tokIdent && toks[k].text == "function" {
		bIdx, bKind := scanJSUntilBraceOrSemi(toks, k+1, end)
		if bKind == "{" {
			closeIdx := matchCloseToken(toks, bIdx, "{", "}")
			return bIdx, closeIdx, true
		}
		return 0, 0, false
	}
	// Optional generic <...> before arrow params.
	if toks[k].kind == tokPunct && toks[k].text == "<" {
		k = matchCloseToken(toks, k, "<", ">") + 1
	}
	if k >= end {
		return 0, 0, false
	}
	if toks[k].kind == tokPunct && toks[k].text == "(" {
		k = matchCloseToken(toks, k, "(", ")") + 1
		// Optional return type annotation ": Type" before "=>".
		if k < end && toks[k].kind == tokPunct && toks[k].text == ":" {
			k++
			for k < end {
				if toks[k].kind == tokPunct {
					if toks[k].text == "=>" {
						break
					}
					if toks[k].text == ";" {
						return 0, 0, false
					}
					switch toks[k].text {
					case "(":
						k = matchCloseToken(toks, k, "(", ")") + 1
						continue
					case "{":
						k = matchCloseToken(toks, k, "{", "}") + 1
						continue
					case "[":
						k = matchCloseToken(toks, k, "[", "]") + 1
						continue
					case "<":
						k = matchCloseToken(toks, k, "<", ">") + 1
						continue
					}
				}
				k++
			}
		}
	} else if toks[k].kind == tokIdent {
		k++
	} else {
		return 0, 0, false
	}
	if k >= end || toks[k].kind != tokPunct || toks[k].text != "=>" {
		return 0, 0, false
	}
	sigEnd := k + 1
	bodyIdx := k + 1
	if bodyIdx < end && toks[bodyIdx].kind == tokPunct && toks[bodyIdx].text == "{" {
		closeIdx := matchCloseToken(toks, bodyIdx, "{", "}")
		return sigEnd, closeIdx, true
	}
	endTok := scanJSStmtEnd(toks, bodyIdx, end)
	return sigEnd, endTok, true
}

func walkJSTS(toks []codeToken, start, end int, inClass bool, entries *[]string) {
	for i := start; i < end && len(*entries) < outlineMaxEntries; {
		i = skipJSDecorators(toks, i, end)
		if i >= end {
			break
		}
		if toks[i].kind == tokPunct && toks[i].text == ";" {
			i++
			continue
		}
		if inClass {
			i = walkJSTSClassMember(toks, i, end, entries)
			continue
		}

		declStart := i
		k := i
		hasExportDefault := false
		for k < end && toks[k].kind == tokIdent {
			switch toks[k].text {
			case "export":
				k++
				if k < end && toks[k].kind == tokIdent && toks[k].text == "default" {
					hasExportDefault = true
					k++
				}
			case "declare", "abstract", "async":
				k++
			case "const":
				if k+1 < end && toks[k+1].kind == tokIdent && toks[k+1].text == "enum" {
					k++
				} else {
					goto doneMods
				}
			default:
				goto doneMods
			}
		}
	doneMods:
		if k >= end {
			break
		}
		if hasExportDefault && (toks[k].text == "(" || toks[k].text == "<" || (toks[k].kind == tokIdent && k+1 < end && toks[k+1].text == "=>")) {
			if sigEnd, endTok, ok := matchJSFuncOrArrowAfterEq(toks, k, end); ok {
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[endTok].endLine, joinTokenSlice(toks, declStart, sigEnd)))
				i = endTok + 1
				continue
			}
		}
		if toks[k].kind != tokIdent {
			i = scanJSStmtEnd(toks, i, end) + 1
			continue
		}
		switch toks[k].text {
		case "class":
			bIdx, bKind := scanJSUntilBraceOrSemi(toks, k+1, end)
			if bKind == "{" {
				closeIdx := matchCloseToken(toks, bIdx, "{", "}")
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[closeIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				walkJSTS(toks, bIdx+1, closeIdx, true, entries)
				i = closeIdx + 1
				continue
			}
			if bKind == ";" {
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[bIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				i = bIdx + 1
				continue
			}
		case "interface", "enum":
			bIdx, bKind := scanJSUntilBraceOrSemi(toks, k+1, end)
			if bKind == "{" {
				closeIdx := matchCloseToken(toks, bIdx, "{", "}")
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[closeIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				i = closeIdx + 1
				continue
			}
			if bKind == ";" {
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[bIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				i = bIdx + 1
				continue
			}
		case "namespace", "module":
			if k+1 < end && (toks[k+1].kind == tokIdent || toks[k+1].kind == tokString) {
				bIdx, bKind := scanJSUntilBraceOrSemi(toks, k+1, end)
				if bKind == "{" {
					closeIdx := matchCloseToken(toks, bIdx, "{", "}")
					*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[closeIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
					walkJSTS(toks, bIdx+1, closeIdx, false, entries)
					i = closeIdx + 1
					continue
				}
			}
		case "function":
			bIdx, bKind := scanJSUntilBraceOrSemi(toks, k+1, end)
			if bKind == "{" {
				closeIdx := matchCloseToken(toks, bIdx, "{", "}")
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[closeIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				i = closeIdx + 1
				continue
			}
			if bKind == ";" {
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[bIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				i = bIdx + 1
				continue
			}
		case "type":
			if k+1 < end && toks[k+1].kind == tokIdent {
				endTok := scanJSStmtEnd(toks, k+1, end)
				sigEnd := endTok + 1
				if endTok < end && toks[endTok].kind == tokPunct && toks[endTok].text == ";" {
					sigEnd = endTok
				}
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[endTok].endLine, joinTokenSlice(toks, declStart, sigEnd)))
				i = endTok + 1
				continue
			}
		case "const", "let", "var":
			if k+1 < end && toks[k+1].kind == tokIdent {
				eqIdx := findJSEqBeforeSemi(toks, k+2, end)
				if eqIdx > 0 && eqIdx+1 < end {
					if sigEnd, endTok, ok := matchJSFuncOrArrowAfterEq(toks, eqIdx+1, end); ok {
						*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[endTok].endLine, joinTokenSlice(toks, declStart, sigEnd)))
						i = endTok + 1
						continue
					}
				}
			}
		}
		i = scanJSStmtEnd(toks, i, end) + 1
	}
}

func findJSEqBeforeSemi(toks []codeToken, i, end int) int {
	for i < end {
		t := toks[i]
		if t.kind == tokPunct {
			switch t.text {
			case "=":
				return i
			case ";", ",":
				return -1
			case "(":
				i = matchCloseToken(toks, i, "(", ")") + 1
				continue
			case "{":
				i = matchCloseToken(toks, i, "{", "}") + 1
				continue
			case "[":
				i = matchCloseToken(toks, i, "[", "]") + 1
				continue
			case "<":
				i = matchCloseToken(toks, i, "<", ">") + 1
				continue
			}
		}
		i++
	}
	return -1
}

func walkJSTSClassMember(toks []codeToken, i, end int, entries *[]string) int {
	declStart := i
	k := i
	for k < end {
		if toks[k].kind == tokIdent {
			switch toks[k].text {
			case "public", "private", "protected", "static", "readonly", "abstract", "override", "declare", "async", "get", "set":
				k++
				continue
			}
		} else if toks[k].kind == tokPunct && toks[k].text == "*" {
			k++
			continue
		}
		break
	}
	if k >= end {
		return end
	}
	// Member name: ident, #private, or [computed].
	nameEnd := k
	if toks[k].kind == tokIdent {
		if isJSControlKeyword(toks[k].text) {
			return scanJSStmtEnd(toks, i, end) + 1
		}
		nameEnd = k + 1
	} else if toks[k].kind == tokPunct && toks[k].text == "[" {
		nameEnd = matchCloseToken(toks, k, "[", "]") + 1
	} else {
		return scanJSStmtEnd(toks, i, end) + 1
	}
	m := nameEnd
	// Optional "?" or "!" on class property/method.
	if m < end && toks[m].kind == tokPunct && (toks[m].text == "?" || toks[m].text == "!") {
		m++
	}
	// Optional generic <...> before method params.
	if m < end && toks[m].kind == tokPunct && toks[m].text == "<" {
		m = matchCloseToken(toks, m, "<", ">") + 1
	}
	if m < end && toks[m].kind == tokPunct && toks[m].text == "(" {
		bIdx, bKind := scanJSUntilBraceOrSemi(toks, m, end)
		if bKind == "{" {
			closeIdx := matchCloseToken(toks, bIdx, "{", "}")
			*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[closeIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
			return closeIdx + 1
		}
		if bKind == ";" {
			*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[bIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
			return bIdx + 1
		}
	}
	// Class field initialized to arrow/function: foo = (x) => { ... }
	eqIdx := findJSEqBeforeSemi(toks, m, end)
	if eqIdx > 0 && eqIdx+1 < end {
		if sigEnd, endTok, ok := matchJSFuncOrArrowAfterEq(toks, eqIdx+1, end); ok {
			*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[endTok].endLine, joinTokenSlice(toks, declStart, sigEnd)))
			return endTok + 1
		}
	}
	return scanJSStmtEnd(toks, i, end) + 1
}

// --- Rust outline extractor ---

func rustOutlineEntries(content string) []string {
	toks := lexRust(content)
	if len(toks) == 0 {
		return nil
	}
	entries := make([]string, 0, 32)
	walkRust(toks, 0, len(toks), &entries)
	return entries
}

func tryScanRustRawString(src string, i, line int) (nextIdx, nextLine int, ok bool) {
	k := i
	if k < len(src) && (src[k] == 'b' || src[k] == 'c') && k+1 < len(src) && src[k+1] == 'r' {
		k += 2
	} else if k < len(src) && src[k] == 'r' {
		k++
	} else {
		return i, line, false
	}
	hashes := 0
	for k < len(src) && src[k] == '#' {
		hashes++
		k++
	}
	if k >= len(src) || src[k] != '"' {
		return i, line, false
	}
	k++
	for k < len(src) {
		if src[k] == '\n' {
			line++
			k++
			continue
		}
		if src[k] == '"' {
			m := k + 1
			matched := 0
			for matched < hashes && m < len(src) && src[m] == '#' {
				matched++
				m++
			}
			if matched == hashes {
				return m, line, true
			}
		}
		k++
	}
	return len(src), line, true
}

func lexRust(src string) []codeToken {
	toks := make([]codeToken, 0, len(src)/8)
	line := 1
	i := 0
	for i < len(src) {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' {
			i++
			continue
		}
		if ch == '\n' {
			line++
			i++
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '/' {
			i += 2
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			depth := 1
			for i < len(src) && depth > 0 {
				if src[i] == '\n' {
					line++
					i++
				} else if i+1 < len(src) && src[i] == '/' && src[i+1] == '*' {
					depth++
					i += 2
				} else if i+1 < len(src) && src[i] == '*' && src[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			continue
		}
		if nextI, nextL, ok := tryScanRustRawString(src, i, line); ok {
			toks = append(toks, codeToken{kind: tokString, text: `"..."`, line: line, endLine: nextL, startOff: i, endOff: nextI})
			i, line = nextI, nextL
			continue
		}
		// Byte/C string literals b"...", c"..." and normal "...".
		if ch == '"' || ((ch == 'b' || ch == 'c') && i+1 < len(src) && src[i+1] == '"') {
			startOff, startLine := i, line
			if ch != '"' {
				i++
			}
			i++
			for i < len(src) {
				if src[i] == '\\' && i+1 < len(src) {
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if src[i] == '\n' {
					line++
				}
				if src[i] == '"' {
					i++
					break
				}
				i++
			}
			toks = append(toks, codeToken{kind: tokString, text: src[startOff:i], line: startLine, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		// Byte char literal b'x'.
		if ch == 'b' && i+1 < len(src) && src[i+1] == '\'' {
			startOff, startLine := i, line
			i += 2
			for i < len(src) && src[i] != '\n' {
				if src[i] == '\\' && i+1 < len(src) {
					i += 2
					continue
				}
				if src[i] == '\'' {
					i++
					break
				}
				i++
			}
			toks = append(toks, codeToken{kind: tokString, text: src[startOff:i], line: startLine, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		// Char literal vs lifetime.
		if ch == '\'' {
			startOff, startLine := i, line
			if i+1 < len(src) && src[i+1] == '\\' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					if src[i] == '\\' && i+1 < len(src) {
						i += 2
						continue
					}
					if src[i] == '\'' {
						i++
						break
					}
					i++
				}
				toks = append(toks, codeToken{kind: tokString, text: src[startOff:i], line: startLine, endLine: line, startOff: startOff, endOff: i})
				continue
			}
			if i+1 < len(src) && src[i+1] != '\'' && src[i+1] != '\n' {
				_, sz := utf8.DecodeRuneInString(src[i+1:])
				if i+1+sz < len(src) && src[i+1+sz] == '\'' {
					i = i + 2 + sz
					toks = append(toks, codeToken{kind: tokString, text: src[startOff:i], line: startLine, endLine: line, startOff: startOff, endOff: i})
					continue
				}
			}
			// Lifetime token ('a, 'static, '_).
			i++
			for i < len(src) && isASCIIIdentCont(src[i]) {
				i++
			}
			toks = append(toks, codeToken{kind: tokIdent, text: src[startOff:i], line: startLine, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		// Raw identifier r#ident.
		if ch == 'r' && i+2 < len(src) && src[i+1] == '#' && isASCIIIdentStart(src[i+2]) {
			startOff := i
			i += 2
			for i < len(src) && isASCIIIdentCont(src[i]) {
				i++
			}
			toks = append(toks, codeToken{kind: tokIdent, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		r, size := utf8.DecodeRuneInString(src[i:])
		if isUnicodeIdentStart(r) {
			startOff := i
			i += size
			for i < len(src) {
				r2, sz2 := utf8.DecodeRuneInString(src[i:])
				if isUnicodeIdentCont(r2) {
					i += sz2
				} else {
					break
				}
			}
			toks = append(toks, codeToken{kind: tokIdent, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch >= '0' && ch <= '9' {
			startOff := i
			for i < len(src) && isASCIIIdentCont(src[i]) {
				i++
			}
			toks = append(toks, codeToken{kind: tokNumber, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch == '-' && i+1 < len(src) && src[i+1] == '>' {
			toks = append(toks, codeToken{kind: tokPunct, text: "->", line: line, endLine: line, startOff: i, endOff: i + 2})
			i += 2
			continue
		}
		if ch == ':' && i+1 < len(src) && src[i+1] == ':' {
			toks = append(toks, codeToken{kind: tokPunct, text: "::", line: line, endLine: line, startOff: i, endOff: i + 2})
			i += 2
			continue
		}
		toks = append(toks, codeToken{kind: tokPunct, text: src[i : i+1], line: line, endLine: line, startOff: i, endOff: i + 1})
		i++
	}
	return toks
}

func scanRustUntilBraceOrSemi(toks []codeToken, i, end int) (int, string) {
	angleDepth := 0
	for i < end {
		t := toks[i]
		if t.kind == tokPunct {
			switch t.text {
			case "(":
				i = matchCloseToken(toks, i, "(", ")") + 1
				continue
			case "[":
				i = matchCloseToken(toks, i, "[", "]") + 1
				continue
			case "<":
				angleDepth++
			case ">":
				if angleDepth > 0 {
					angleDepth--
				}
			case "{":
				if angleDepth == 0 {
					return i, "{"
				}
				i = matchCloseToken(toks, i, "{", "}") + 1
				continue
			case ";":
				if angleDepth == 0 {
					return i, ";"
				}
			}
		}
		i++
	}
	return -1, ""
}

func scanRustUntilSemi(toks []codeToken, i, end int) int {
	for i < end {
		t := toks[i]
		if t.kind == tokPunct {
			switch t.text {
			case ";":
				return i
			case "{":
				i = matchCloseToken(toks, i, "{", "}") + 1
				continue
			case "(":
				i = matchCloseToken(toks, i, "(", ")") + 1
				continue
			case "[":
				i = matchCloseToken(toks, i, "[", "]") + 1
				continue
			}
		}
		i++
	}
	return end - 1
}

func walkRust(toks []codeToken, start, end int, entries *[]string) {
	for i := start; i < end && len(*entries) < outlineMaxEntries; {
		if toks[i].kind == tokPunct && toks[i].text == ";" {
			i++
			continue
		}
		// Skip attributes #[...] and #![...].
		if toks[i].kind == tokPunct && toks[i].text == "#" {
			k := i + 1
			if k < end && toks[k].kind == tokPunct && toks[k].text == "!" {
				k++
			}
			if k < end && toks[k].kind == tokPunct && toks[k].text == "[" {
				i = matchCloseToken(toks, k, "[", "]") + 1
				continue
			}
		}

		declStart := i
		k := i
		sawExtern := false
		for k < end && toks[k].kind == tokIdent {
			switch toks[k].text {
			case "pub":
				k++
				if k < end && toks[k].kind == tokPunct && toks[k].text == "(" {
					k = matchCloseToken(toks, k, "(", ")") + 1
				}
			case "default", "async", "unsafe":
				k++
			case "const":
				if k+1 < end && toks[k+1].kind == tokIdent && (toks[k+1].text == "fn" || toks[k+1].text == "unsafe" || toks[k+1].text == "extern") {
					k++
				} else {
					goto doneRustMods
				}
			case "extern":
				sawExtern = true
				k++
				if k < end && toks[k].kind == tokString {
					k++
				}
			default:
				goto doneRustMods
			}
		}
	doneRustMods:
		if k >= end {
			break
		}
		// extern "C" { ... } block
		if sawExtern && toks[k].kind == tokPunct && toks[k].text == "{" {
			closeIdx := matchCloseToken(toks, k, "{", "}")
			walkRust(toks, k+1, closeIdx, entries)
			i = closeIdx + 1
			continue
		}
		if toks[k].kind != tokIdent {
			i = scanRustUntilSemi(toks, i, end) + 1
			continue
		}
		switch toks[k].text {
		case "macro_rules":
			if k+2 < end && toks[k+1].kind == tokPunct && toks[k+1].text == "!" && toks[k+2].kind == tokIdent {
				d := k + 3
				if d < end && toks[d].kind == tokPunct && (toks[d].text == "{" || toks[d].text == "(" || toks[d].text == "[") {
					closeText := "}"
					if toks[d].text == "(" {
						closeText = ")"
					} else if toks[d].text == "[" {
						closeText = "]"
					}
					closeIdx := matchCloseToken(toks, d, toks[d].text, closeText)
					endTok := closeIdx
					if closeText != "}" && closeIdx+1 < end && toks[closeIdx+1].kind == tokPunct && toks[closeIdx+1].text == ";" {
						endTok = closeIdx + 1
					}
					*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[endTok].endLine, joinTokenSlice(toks, declStart, d)))
					i = endTok + 1
					continue
				}
			}
		case "mod":
			bIdx, bKind := scanRustUntilBraceOrSemi(toks, k+1, end)
			if bKind == "{" {
				closeIdx := matchCloseToken(toks, bIdx, "{", "}")
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[closeIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				walkRust(toks, bIdx+1, closeIdx, entries)
				i = closeIdx + 1
				continue
			}
			if bKind == ";" {
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[bIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				i = bIdx + 1
				continue
			}
		case "struct", "enum", "union":
			bIdx, bKind := scanRustUntilBraceOrSemi(toks, k+1, end)
			if bKind == "{" {
				closeIdx := matchCloseToken(toks, bIdx, "{", "}")
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[closeIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				i = closeIdx + 1
				continue
			}
			if bKind == ";" {
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[bIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				i = bIdx + 1
				continue
			}
		case "trait", "impl":
			bIdx, bKind := scanRustUntilBraceOrSemi(toks, k+1, end)
			if bKind == "{" {
				closeIdx := matchCloseToken(toks, bIdx, "{", "}")
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[closeIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				walkRust(toks, bIdx+1, closeIdx, entries)
				i = closeIdx + 1
				continue
			}
		case "fn":
			bIdx, bKind := scanRustUntilBraceOrSemi(toks, k+1, end)
			if bKind == "{" {
				closeIdx := matchCloseToken(toks, bIdx, "{", "}")
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[closeIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				i = closeIdx + 1
				continue
			}
			if bKind == ";" {
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[bIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				i = bIdx + 1
				continue
			}
		case "type", "const", "static":
			semiIdx := scanRustUntilSemi(toks, k+1, end)
			sigEnd := semiIdx
			if semiIdx < end && toks[semiIdx].text != ";" {
				sigEnd = semiIdx + 1
			}
			*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[semiIdx].endLine, joinTokenSlice(toks, declStart, sigEnd)))
			i = semiIdx + 1
			continue
		}
		// Skip unrecognized item (e.g. use ..., macro invocation foo!{...}).
		bIdx, bKind := scanRustUntilBraceOrSemi(toks, i, end)
		if bKind == "{" {
			i = matchCloseToken(toks, bIdx, "{", "}") + 1
		} else if bKind == ";" {
			i = bIdx + 1
		} else {
			break
		}
	}
}

// --- Python outline extractor ---

type pyBlock struct {
	entryIdx        int
	indent          int
	lastContentLine int
	waitingColon    bool
	sigBuf          strings.Builder
}

func pythonIndent(line string) int {
	col := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			col++
		case '\t':
			col = ((col / 8) + 1) * 8
		default:
			return col
		}
	}
	return col
}

func isPythonDeclStart(trimmed string) bool {
	if strings.HasPrefix(trimmed, "class ") || strings.HasPrefix(trimmed, "class\t") {
		return true
	}
	if strings.HasPrefix(trimmed, "def ") || strings.HasPrefix(trimmed, "def\t") {
		return true
	}
	if strings.HasPrefix(trimmed, "async ") || strings.HasPrefix(trimmed, "async\t") {
		rest := strings.TrimLeft(trimmed[len("async"):], " \t")
		return strings.HasPrefix(rest, "def ") || strings.HasPrefix(rest, "def\t")
	}
	return false
}

// scanPythonLine scans a single physical Python line, updating tripleQuote and parenDepth.
// It returns the code substring without any trailing comment, whether the line has code/string
// content, whether the line ends with an explicit backslash continuation, and the byte index
// in codePart of the first ':' at parenDepth == 0 (or -1).
func scanPythonLine(line string, tripleQuote *string, parenDepth *int) (codePart string, hasContent bool, endsBackslash bool, colonIdx int) {
	colonIdx = -1
	commentAt := len(line)
	startedInTriple := *tripleQuote != ""
	if startedInTriple {
		hasContent = true
	}
	i := 0
	for i < len(line) {
		if *tripleQuote != "" {
			q := *tripleQuote
			if line[i] == '\\' && i+1 < len(line) {
				i += 2
				continue
			}
			if strings.HasPrefix(line[i:], q) {
				*tripleQuote = ""
				i += 3
				continue
			}
			i++
			continue
		}
		ch := line[i]
		if ch == ' ' || ch == '\t' {
			i++
			continue
		}
		if ch == '#' {
			commentAt = i
			break
		}
		hasContent = true
		if strings.HasPrefix(line[i:], `"""`) {
			*tripleQuote = `"""`
			i += 3
			continue
		}
		if strings.HasPrefix(line[i:], `'''`) {
			*tripleQuote = `'''`
			i += 3
			continue
		}
		if ch == '\'' || ch == '"' {
			q := ch
			i++
			for i < len(line) {
				if line[i] == '\\' && i+1 < len(line) {
					i += 2
					continue
				}
				if line[i] == q {
					i++
					break
				}
				i++
			}
			continue
		}
		switch ch {
		case '(', '[', '{':
			*parenDepth++
		case ')', ']', '}':
			if *parenDepth > 0 {
				*parenDepth--
			}
		case ':':
			if *parenDepth == 0 && colonIdx < 0 {
				colonIdx = i
			}
		}
		i++
	}
	codePart = line[:commentAt]
	trimmedRight := strings.TrimRight(codePart, " \t")
	if *tripleQuote == "" && strings.HasSuffix(trimmedRight, `\`) {
		endsBackslash = true
		codePart = strings.TrimSuffix(trimmedRight, `\`)
		if colonIdx >= len(codePart) {
			colonIdx = -1
		}
	}
	return codePart, hasContent, endsBackslash, colonIdx
}

func pythonOutlineEntries(content string) []string {
	lines := splitOutlineLines(content)
	if len(lines) == 0 {
		return nil
	}
	items := make([]outlineItem, 0, 32)
	stack := make([]*pyBlock, 0, 8)
	tripleQuote := ""
	parenDepth := 0
	lineContinued := false

	closeBlocksAtIndent := func(indent int) {
		for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			items[top.entryIdx].end = top.lastContentLine
			if top.waitingColon {
				items[top.entryIdx].sig = top.sigBuf.String()
			}
		}
	}

	for idx, line := range lines {
		lineNum := idx + 1
		isContinuation := tripleQuote != "" || parenDepth > 0 || lineContinued
		codePart, hasContent, endsBackslash, colonIdx := scanPythonLine(line, &tripleQuote, &parenDepth)
		lineContinued = endsBackslash

		if !isContinuation && !hasContent {
			continue
		}
		if isContinuation {
			for _, b := range stack {
				b.lastContentLine = lineNum
			}
			if len(stack) > 0 && stack[len(stack)-1].waitingColon {
				top := stack[len(stack)-1]
				if colonIdx >= 0 {
					top.sigBuf.WriteByte(' ')
					top.sigBuf.WriteString(strings.TrimSpace(codePart[:colonIdx+1]))
					top.waitingColon = false
					items[top.entryIdx].sig = top.sigBuf.String()
					if strings.TrimSpace(codePart[colonIdx+1:]) != "" {
						items[top.entryIdx].end = lineNum
						stack = stack[:len(stack)-1]
					}
				} else {
					top.sigBuf.WriteByte(' ')
					top.sigBuf.WriteString(strings.TrimSpace(codePart))
				}
			}
			continue
		}

		indent := pythonIndent(line)
		closeBlocksAtIndent(indent)
		for _, b := range stack {
			b.lastContentLine = lineNum
		}

		trimmed := strings.TrimSpace(codePart)
		if isPythonDeclStart(trimmed) && len(items) < outlineMaxEntries {
			entryIdx := len(items)
			if colonIdx >= 0 {
				sig := strings.TrimSpace(codePart[:colonIdx+1])
				items = append(items, outlineItem{start: lineNum, end: lineNum, sig: sig})
				if strings.TrimSpace(codePart[colonIdx+1:]) == "" {
					stack = append(stack, &pyBlock{
						entryIdx:        entryIdx,
						indent:          indent,
						lastContentLine: lineNum,
					})
				}
			} else {
				items = append(items, outlineItem{start: lineNum, end: lineNum})
				b := &pyBlock{
					entryIdx:        entryIdx,
					indent:          indent,
					lastContentLine: lineNum,
					waitingColon:    true,
				}
				b.sigBuf.WriteString(trimmed)
				stack = append(stack, b)
			}
		}
	}
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		items[top.entryIdx].end = top.lastContentLine
		if top.waitingColon {
			items[top.entryIdx].sig = top.sigBuf.String()
		}
	}
	entries := make([]string, 0, len(items))
	for _, it := range items {
		entries = append(entries, formatOutlineEntry(it.start, it.end, it.sig))
	}
	return entries
}

// --- C / C++ outline extractor ---

func cppOutlineEntries(content string) []string {
	toks := lexCPP(content)
	if len(toks) == 0 {
		return nil
	}
	entries := make([]string, 0, 32)
	walkCPP(toks, 0, len(toks), false, &entries)
	return entries
}

func tryScanCPPRawString(src string, i, line int) (int, int, bool) {
	k := i
	switch {
	case strings.HasPrefix(src[k:], `u8R"`):
		k += 4
	case strings.HasPrefix(src[k:], `uR"`), strings.HasPrefix(src[k:], `UR"`), strings.HasPrefix(src[k:], `LR"`):
		k += 3
	case strings.HasPrefix(src[k:], `R"`):
		k += 2
	default:
		return i, line, false
	}
	delimStart := k
	for k < len(src) && src[k] != '(' && src[k] != '\n' && src[k] != ' ' && src[k] != '\t' && src[k] != '\\' && (k-delimStart) <= 16 {
		k++
	}
	if k >= len(src) || src[k] != '(' {
		return i, line, false
	}
	closeMarker := ")" + src[delimStart:k] + `"`
	k++
	for k < len(src) {
		if strings.HasPrefix(src[k:], closeMarker) {
			return k + len(closeMarker), line, true
		}
		if src[k] == '\n' {
			line++
		}
		k++
	}
	return len(src), line, true
}

func lexCPP(src string) []codeToken {
	toks := make([]codeToken, 0, len(src)/8)
	line := 1
	i := 0
	atLineStart := true
	for i < len(src) {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' {
			i++
			continue
		}
		if ch == '\n' {
			line++
			atLineStart = true
			i++
			continue
		}
		// Preprocessor directive at start of line.
		if ch == '#' && atLineStart {
			for i < len(src) {
				if src[i] == '\\' && i+1 < len(src) {
					if src[i+1] == '\r' && i+2 < len(src) && src[i+2] == '\n' {
						line++
						i += 3
						continue
					}
					if src[i+1] == '\n' {
						line++
						i += 2
						continue
					}
				}
				if src[i] == '\n' {
					line++
					i++
					break
				}
				i++
			}
			atLineStart = true
			continue
		}
		atLineStart = false
		if ch == '/' && i+1 < len(src) && src[i+1] == '/' {
			i += 2
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i+1 < len(src) {
				i += 2
			} else {
				i = len(src)
			}
			continue
		}
		if nextI, nextL, ok := tryScanCPPRawString(src, i, line); ok {
			toks = append(toks, codeToken{kind: tokString, text: `R"(...)"`, line: line, endLine: nextL, startOff: i, endOff: nextI})
			i, line = nextI, nextL
			continue
		}
		if ch == '"' || ch == '\'' {
			startOff, startLine := i, line
			q := ch
			i++
			for i < len(src) {
				if src[i] == '\\' && i+1 < len(src) {
					if src[i+1] == '\n' {
						line++
					}
					i += 2
					continue
				}
				if src[i] == '\n' {
					line++
					i++
					break
				}
				if src[i] == q {
					i++
					break
				}
				i++
			}
			toks = append(toks, codeToken{kind: tokString, text: src[startOff:i], line: startLine, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		r, size := utf8.DecodeRuneInString(src[i:])
		if isUnicodeIdentStart(r) {
			startOff := i
			i += size
			for i < len(src) {
				r2, sz2 := utf8.DecodeRuneInString(src[i:])
				if isUnicodeIdentCont(r2) {
					i += sz2
				} else {
					break
				}
			}
			toks = append(toks, codeToken{kind: tokIdent, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch >= '0' && ch <= '9' {
			startOff := i
			for i < len(src) && (isASCIIIdentCont(src[i]) || src[i] == '.' || src[i] == '\'') {
				i++
			}
			toks = append(toks, codeToken{kind: tokNumber, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch == ':' && i+1 < len(src) && src[i+1] == ':' {
			toks = append(toks, codeToken{kind: tokPunct, text: "::", line: line, endLine: line, startOff: i, endOff: i + 2})
			i += 2
			continue
		}
		if ch == '-' && i+1 < len(src) && src[i+1] == '>' {
			toks = append(toks, codeToken{kind: tokPunct, text: "->", line: line, endLine: line, startOff: i, endOff: i + 2})
			i += 2
			continue
		}
		toks = append(toks, codeToken{kind: tokPunct, text: src[i : i+1], line: line, endLine: line, startOff: i, endOff: i + 1})
		i++
	}
	return toks
}

func skipCPPAngles(toks []codeToken, openIdx, end int) int {
	depth := 0
	for i := openIdx; i < end; i++ {
		if toks[i].kind != tokPunct {
			continue
		}
		switch toks[i].text {
		case "<":
			depth++
		case ">":
			depth--
			if depth == 0 {
				return i
			}
		case "(":
			i = matchCloseToken(toks, i, "(", ")")
		}
	}
	return end - 1
}

func scanCPPStatement(toks []codeToken, i, end int) (braceIdx, semiIdx int, hasParen, hasEqBeforeParenOrBrace bool) {
	braceIdx = -1
	semiIdx = -1
	for i < end {
		t := toks[i]
		if t.kind == tokPunct {
			switch t.text {
			case ";":
				return -1, i, hasParen, hasEqBeforeParenOrBrace
			case "{":
				return i, -1, hasParen, hasEqBeforeParenOrBrace
			case "=":
				if !hasParen {
					hasEqBeforeParenOrBrace = true
				}
			case "(":
				hasParen = true
				i = matchCloseToken(toks, i, "(", ")") + 1
				continue
			case "[":
				i = matchCloseToken(toks, i, "[", "]") + 1
				continue
			}
		}
		i++
	}
	return -1, -1, hasParen, hasEqBeforeParenOrBrace
}

func scanCPPUntilSemi(toks []codeToken, i, end int) int {
	for i < end {
		t := toks[i]
		if t.kind == tokPunct {
			switch t.text {
			case ";":
				return i
			case "{":
				i = matchCloseToken(toks, i, "{", "}") + 1
				continue
			case "(":
				i = matchCloseToken(toks, i, "(", ")") + 1
				continue
			case "[":
				i = matchCloseToken(toks, i, "[", "]") + 1
				continue
			}
		}
		i++
	}
	return end - 1
}

func isCPPControlKeyword(s string) bool {
	switch s {
	case "if", "for", "while", "switch", "catch", "else", "do", "try", "return", "case", "default", "goto", "break", "continue", "delete", "throw":
		return true
	}
	return false
}

func walkCPP(toks []codeToken, start, end int, inClass bool, entries *[]string) {
	for i := start; i < end && len(*entries) < outlineMaxEntries; {
		if toks[i].kind == tokPunct && toks[i].text == ";" {
			i++
			continue
		}
		// Class access specifiers: public:, private:, protected:
		if inClass && toks[i].kind == tokIdent && (toks[i].text == "public" || toks[i].text == "private" || toks[i].text == "protected") &&
			i+1 < end && toks[i+1].kind == tokPunct && toks[i+1].text == ":" {
			i += 2
			continue
		}

		declStart := i
		k := i
		// Optional template <...> prefix (may repeat for nested templates).
		for k < end && toks[k].kind == tokIdent && toks[k].text == "template" {
			k++
			if k < end && toks[k].kind == tokPunct && toks[k].text == "<" {
				k = skipCPPAngles(toks, k, end) + 1
			}
		}
		if k >= end {
			break
		}

		// extern "C" { ... }
		if toks[k].kind == tokIdent && toks[k].text == "extern" && k+2 < end && toks[k+1].kind == tokString && toks[k+2].kind == tokPunct && toks[k+2].text == "{" {
			closeIdx := matchCloseToken(toks, k+2, "{", "}")
			walkCPP(toks, k+3, closeIdx, false, entries)
			i = closeIdx + 1
			continue
		}

		// inline namespace / namespace
		nsIdx := k
		if toks[nsIdx].kind == tokIdent && toks[nsIdx].text == "inline" && nsIdx+1 < end && toks[nsIdx+1].kind == tokIdent && toks[nsIdx+1].text == "namespace" {
			nsIdx++
		}
		if toks[nsIdx].kind == tokIdent && toks[nsIdx].text == "namespace" {
			bIdx, sIdx, _, hasEq := scanCPPStatement(toks, nsIdx+1, end)
			if bIdx >= 0 && !hasEq {
				closeIdx := matchCloseToken(toks, bIdx, "{", "}")
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[closeIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
				walkCPP(toks, bIdx+1, closeIdx, false, entries)
				i = closeIdx + 1
				continue
			}
			if sIdx >= 0 {
				i = sIdx + 1
				continue
			}
			break
		}

		// typedef ... ;
		if toks[k].kind == tokIdent && toks[k].text == "typedef" {
			semiIdx := scanCPPUntilSemi(toks, k+1, end)
			sig := joinTokenSlice(toks, declStart, semiIdx)
			// Compact embedded struct/union/enum body in typedef struct Foo { ... } Alias;
			for b := k + 1; b < semiIdx; b++ {
				if toks[b].kind == tokPunct && toks[b].text == "{" {
					c := matchCloseToken(toks, b, "{", "}")
					if c < semiIdx {
						sig = strings.TrimSpace(joinTokenSlice(toks, declStart, b) + " { ... } " + joinTokenSlice(toks, c+1, semiIdx))
					}
					break
				}
			}
			*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[semiIdx].endLine, sig))
			i = semiIdx + 1
			continue
		}

		// using Alias = ... ; (skip "using namespace ...;")
		if toks[k].kind == tokIdent && toks[k].text == "using" {
			semiIdx := scanCPPUntilSemi(toks, k+1, end)
			if k+1 < semiIdx && !(toks[k+1].kind == tokIdent && toks[k+1].text == "namespace") {
				hasEq := false
				for m := k + 1; m < semiIdx; m++ {
					if toks[m].kind == tokPunct && toks[m].text == "=" {
						hasEq = true
						break
					}
				}
				if hasEq {
					*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[semiIdx].endLine, joinTokenSlice(toks, declStart, semiIdx)))
				}
			}
			i = semiIdx + 1
			continue
		}

		// class / struct / union / enum definitions (not functions returning struct Foo or var initializers).
		if toks[k].kind == tokIdent && (toks[k].text == "class" || toks[k].text == "struct" || toks[k].text == "union" || toks[k].text == "enum") {
			kw := toks[k].text
			bIdx, sIdx, hasParen, hasEq := scanCPPStatement(toks, k+1, end)
			if bIdx >= 0 && !hasParen && !hasEq {
				closeIdx := matchCloseToken(toks, bIdx, "{", "}")
				endTok := closeIdx
				if closeIdx+1 < end && toks[closeIdx+1].kind == tokPunct && toks[closeIdx+1].text == ";" {
					endTok = closeIdx + 1
				}
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[endTok].endLine, joinTokenSlice(toks, declStart, bIdx)))
				if kw == "class" || kw == "struct" {
					walkCPP(toks, bIdx+1, closeIdx, true, entries)
				}
				i = endTok + 1
				continue
			}
			if sIdx >= 0 && !hasParen {
				i = sIdx + 1
				continue
			}
			// Fall through if hasParen (e.g. "struct Node *make_node(int x) { ... }").
		}

		// Function / method definition: contains (...) before '{' and no '=' before '('.
		bIdx, sIdx, hasParen, hasEq := scanCPPStatement(toks, k, end)
		if bIdx >= 0 {
			closeIdx := matchCloseToken(toks, bIdx, "{", "}")
			if hasParen && !hasEq && !(toks[k].kind == tokIdent && isCPPControlKeyword(toks[k].text)) {
				*entries = append(*entries, formatOutlineEntry(toks[declStart].line, toks[closeIdx].endLine, joinTokenSlice(toks, declStart, bIdx)))
			}
			i = closeIdx + 1
			continue
		}
		if sIdx >= 0 {
			i = sIdx + 1
			continue
		}
		break
	}
}

// --- Nix outline extractor ---

func nixOutlineEntries(content string) []string {
	toks := lexNix(content)
	if len(toks) == 0 {
		return nil
	}
	entries := make([]string, 0, 32)
	walkNixExpr(toks, 0, len(toks), 0, &entries)
	return entries
}

func scanNixInterp(src string, i, line int) (int, int) {
	depth := 1
	for i < len(src) && depth > 0 {
		ch := src[i]
		switch ch {
		case '\n':
			line++
			i++
		case '{':
			depth++
			i++
		case '}':
			depth--
			i++
		case '"':
			i, line = scanNixDoubleString(src, i, line)
		case '\'':
			if i+1 < len(src) && src[i+1] == '\'' {
				i, line = scanNixIndentedString(src, i, line)
			} else {
				i++
			}
		case '#':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case '/':
			if i+1 < len(src) && src[i+1] == '*' {
				i += 2
				for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
					if src[i] == '\n' {
						line++
					}
					i++
				}
				if i+1 < len(src) {
					i += 2
				}
			} else {
				i++
			}
		default:
			i++
		}
	}
	return i, line
}

func scanNixDoubleString(src string, i, line int) (int, int) {
	i++ // skip opening '"'
	for i < len(src) {
		ch := src[i]
		if ch == '\\' && i+1 < len(src) {
			if src[i+1] == '\n' {
				line++
			}
			i += 2
			continue
		}
		if ch == '\n' {
			line++
			i++
			continue
		}
		if ch == '"' {
			return i + 1, line
		}
		if ch == '$' && i+1 < len(src) && src[i+1] == '{' {
			i, line = scanNixInterp(src, i+2, line)
			continue
		}
		i++
	}
	return i, line
}

func scanNixIndentedString(src string, i, line int) (int, int) {
	i += 2 // skip opening ''
	for i < len(src) {
		if src[i] == '\n' {
			line++
			i++
			continue
		}
		if src[i] == '\'' && i+1 < len(src) && src[i+1] == '\'' {
			if i+2 < len(src) {
				next := src[i+2]
				if next == '\'' || next == '$' {
					i += 3
					continue
				}
				if next == '\\' && i+3 < len(src) {
					if src[i+3] == '\n' {
						line++
					}
					i += 4
					continue
				}
			}
			return i + 2, line
		}
		if src[i] == '$' && i+1 < len(src) && src[i+1] == '{' {
			i, line = scanNixInterp(src, i+2, line)
			continue
		}
		i++
	}
	return i, line
}

func lexNix(src string) []codeToken {
	toks := make([]codeToken, 0, len(src)/8)
	line := 1
	i := 0
	for i < len(src) {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' {
			i++
			continue
		}
		if ch == '\n' {
			line++
			i++
			continue
		}
		if ch == '#' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i+1 < len(src) {
				i += 2
			} else {
				i = len(src)
			}
			continue
		}
		if ch == '"' {
			startOff, startLine := i, line
			i, line = scanNixDoubleString(src, i, line)
			text := src[startOff:i]
			if line > startLine {
				text = `"..."`
			}
			toks = append(toks, codeToken{kind: tokString, text: text, line: startLine, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch == '\'' && i+1 < len(src) && src[i+1] == '\'' {
			startOff, startLine := i, line
			i, line = scanNixIndentedString(src, i, line)
			toks = append(toks, codeToken{kind: tokString, text: "''...''", line: startLine, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if isASCIIIdentStart(ch) {
			startOff := i
			i++
			for i < len(src) && (isASCIIIdentCont(src[i]) || src[i] == '-' || src[i] == '\'') {
				i++
			}
			toks = append(toks, codeToken{kind: tokIdent, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch >= '0' && ch <= '9' {
			startOff := i
			for i < len(src) && (isASCIIIdentCont(src[i]) || src[i] == '.') {
				i++
			}
			toks = append(toks, codeToken{kind: tokNumber, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch == '.' && i+2 < len(src) && src[i+1] == '.' && src[i+2] == '.' {
			toks = append(toks, codeToken{kind: tokPunct, text: "...", line: line, endLine: line, startOff: i, endOff: i + 3})
			i += 3
			continue
		}
		// Nix relative/absolute path literals (e.g. ./module.nix, ../a/b.nix).
		if (ch == '.' && i+1 < len(src) && src[i+1] == '/') ||
			(ch == '.' && i+2 < len(src) && src[i+1] == '.' && src[i+2] == '/') {
			startOff := i
			for i < len(src) && (isASCIIIdentCont(src[i]) || src[i] == '.' || src[i] == '/' || src[i] == '-' || src[i] == '+') {
				i++
			}
			toks = append(toks, codeToken{kind: tokIdent, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		toks = append(toks, codeToken{kind: tokPunct, text: src[i : i+1], line: line, endLine: line, startOff: i, endOff: i + 1})
		i++
	}
	return toks
}

// trySkipNixLambda checks if toks[i:end] starts with a Nix lambda header (x:, { ... }:,
// x@{ ... }:, or { ... }@x:) and returns the index immediately after ':'.
func trySkipNixLambda(toks []codeToken, i, end int) (int, bool) {
	if i >= end {
		return i, false
	}
	if toks[i].kind == tokIdent && i+1 < end && toks[i+1].kind == tokPunct && toks[i+1].text == ":" {
		return i + 2, true
	}
	if toks[i].kind == tokIdent && i+2 < end && toks[i+1].kind == tokPunct && toks[i+1].text == "@" &&
		toks[i+2].kind == tokPunct && toks[i+2].text == "{" {
		c := matchCloseToken(toks, i+2, "{", "}")
		if c+1 < end && toks[c+1].kind == tokPunct && toks[c+1].text == ":" {
			return c + 2, true
		}
	}
	if toks[i].kind == tokPunct && toks[i].text == "{" {
		c := matchCloseToken(toks, i, "{", "}")
		if c+1 < end && toks[c+1].kind == tokPunct && toks[c+1].text == ":" {
			return c + 2, true
		}
		if c+3 < end && toks[c+1].kind == tokPunct && toks[c+1].text == "@" &&
			toks[c+2].kind == tokIdent && toks[c+3].kind == tokPunct && toks[c+3].text == ":" {
			return c + 4, true
		}
	}
	return i, false
}

func findNixMatchingIn(toks []codeToken, letIdx, end int) int {
	letDepth := 0
	for i := letIdx; i < end; i++ {
		if toks[i].kind == tokPunct {
			switch toks[i].text {
			case "{":
				i = matchCloseToken(toks, i, "{", "}")
				continue
			case "(":
				i = matchCloseToken(toks, i, "(", ")")
				continue
			case "[":
				i = matchCloseToken(toks, i, "[", "]")
				continue
			}
		}
		if toks[i].kind == tokIdent {
			if toks[i].text == "let" {
				letDepth++
			} else if toks[i].text == "in" {
				letDepth--
				if letDepth == 0 {
					return i
				}
			}
		}
	}
	return -1
}

func scanNixBindingSemi(toks []codeToken, i, end int) int {
	for i < end {
		t := toks[i]
		if t.kind == tokPunct {
			switch t.text {
			case ";":
				return i
			case "{":
				i = matchCloseToken(toks, i, "{", "}") + 1
				continue
			case "(":
				i = matchCloseToken(toks, i, "(", ")") + 1
				continue
			case "[":
				i = matchCloseToken(toks, i, "[", "]") + 1
				continue
			}
		}
		if t.kind == tokIdent && t.text == "let" {
			inIdx := findNixMatchingIn(toks, i, end)
			if inIdx > i {
				i = inIdx + 1
				continue
			}
		}
		i++
	}
	return end - 1
}

func isNixSectionAttr(attr string) bool {
	head := attr
	if dot := strings.IndexByte(attr, '.'); dot >= 0 {
		head = attr[:dot]
	}
	switch head {
	case "outputs", "packages", "nixosModules", "nixosConfigurations", "homeConfigurations",
		"devShells", "overlays", "checks", "apps", "lib", "inputs", "options", "config":
		return true
	}
	return false
}

func walkNixExpr(toks []codeToken, start, end, depth int, entries *[]string) {
	i := start
	for i < end && len(*entries) < outlineMaxEntries {
		if toks[i].kind == tokPunct && toks[i].text == "(" {
			c := matchCloseToken(toks, i, "(", ")")
			if c == end-1 {
				i++
				end = c
				continue
			}
		}
		if next, ok := trySkipNixLambda(toks, i, end); ok {
			i = next
			continue
		}
		if toks[i].kind == tokIdent && toks[i].text == "let" {
			inIdx := findNixMatchingIn(toks, i, end)
			if inIdx > i {
				walkNixBindings(toks, i+1, inIdx, depth, entries)
				i = inIdx + 1
				continue
			}
			break
		}
		if toks[i].kind == tokIdent && toks[i].text == "rec" && i+1 < end && toks[i+1].kind == tokPunct && toks[i+1].text == "{" {
			i++
		}
		if toks[i].kind == tokPunct && toks[i].text == "{" {
			closeIdx := matchCloseToken(toks, i, "{", "}")
			walkNixBindings(toks, i+1, closeIdx, depth, entries)
			return
		}
		return
	}
}

func walkNixBindings(toks []codeToken, start, end, depth int, entries *[]string) {
	for i := start; i < end && len(*entries) < outlineMaxEntries; {
		if toks[i].kind == tokPunct && toks[i].text == ";" {
			i++
			continue
		}
		if toks[i].kind == tokIdent && toks[i].text == "inherit" {
			i = scanNixBindingSemi(toks, i+1, end) + 1
			continue
		}
		attrStart := i
		k := i
		for k < end {
			if toks[k].kind == tokIdent || toks[k].kind == tokString {
				k++
				if k < end && toks[k].kind == tokPunct && toks[k].text == "." {
					k++
					continue
				}
			}
			break
		}
		if k == attrStart || k >= end || toks[k].kind != tokPunct || toks[k].text != "=" {
			i = scanNixBindingSemi(toks, i, end) + 1
			continue
		}
		rhsStart := k + 1
		semiIdx := scanNixBindingSemi(toks, rhsStart, end)
		attrText := joinTokenSlice(toks, attrStart, k)
		sig := formatNixBindingSig(toks, attrText, rhsStart, semiIdx)
		*entries = append(*entries, formatOutlineEntry(toks[attrStart].line, toks[semiIdx].endLine, sig))

		if depth < 2 && rhsStart < semiIdx {
			_, rhsIsLambda := trySkipNixLambda(toks, rhsStart, semiIdx)
			if (depth == 0 && rhsIsLambda) || isNixSectionAttr(attrText) {
				walkNixExpr(toks, rhsStart, semiIdx, depth+1, entries)
			}
		}
		i = semiIdx + 1
	}
}

func formatNixBindingSig(toks []codeToken, attrText string, rhsStart, semiIdx int) string {
	if rhsStart >= semiIdx {
		return attrText + " ="
	}
	if next, ok := trySkipNixLambda(toks, rhsStart, semiIdx); ok {
		return attrText + " = " + joinTokenSlice(toks, rhsStart, next)
	}
	if toks[rhsStart].kind == tokPunct && toks[rhsStart].text == "{" {
		return attrText + " = { ... }"
	}
	if toks[rhsStart].kind == tokIdent && toks[rhsStart].text == "rec" && rhsStart+1 < semiIdx &&
		toks[rhsStart+1].kind == tokPunct && toks[rhsStart+1].text == "{" {
		return attrText + " = rec { ... }"
	}
	if toks[rhsStart].line == toks[semiIdx].endLine {
		return attrText + " = " + joinTokenSlice(toks, rhsStart, semiIdx)
	}
	firstLine := toks[rhsStart].line
	cut := rhsStart
	for cut < semiIdx && toks[cut].line == firstLine {
		if toks[cut].kind == tokPunct && toks[cut].text == "{" {
			break
		}
		cut++
	}
	if cut == rhsStart {
		cut = rhsStart + 1
	}
	return attrText + " = " + joinTokenSlice(toks, rhsStart, cut)
}

// --- TOML outline extractor ---

func tomlOutlineEntries(content string) []string {
	lines := splitOutlineLines(content)
	if len(lines) == 0 {
		return nil
	}
	items := make([]outlineItem, 0, 16)
	activeIdx := -1
	multiQuote := ""
	bracketDepth := 0

	for idx, line := range lines {
		lineNum := idx + 1
		if multiQuote != "" {
			if activeIdx >= 0 {
				items[activeIdx].end = lineNum
			}
			scanTOMLLineState(line, &multiQuote, &bracketDepth)
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if bracketDepth == 0 {
			if header, ok := parseTOMLTableHeader(trimmed); ok {
				if len(items) >= outlineMaxEntries {
					break
				}
				items = append(items, outlineItem{start: lineNum, end: lineNum, sig: header})
				activeIdx = len(items) - 1
				continue
			}
		}
		if activeIdx >= 0 {
			items[activeIdx].end = lineNum
		}
		scanTOMLLineState(line, &multiQuote, &bracketDepth)
	}
	entries := make([]string, 0, len(items))
	for _, it := range items {
		entries = append(entries, formatOutlineEntry(it.start, it.end, it.sig))
	}
	return entries
}

// parseTOMLTableHeader parses "[table]" or "[[array.of.tables]]" (stripping any trailing # comment).
func parseTOMLTableHeader(trimmed string) (string, bool) {
	if !strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	double := strings.HasPrefix(trimmed, "[[")
	openLen := 1
	if double {
		openLen = 2
	}
	i := openLen
	for i < len(trimmed) {
		ch := trimmed[i]
		if ch == '"' {
			i++
			for i < len(trimmed) {
				if trimmed[i] == '\\' && i+1 < len(trimmed) {
					i += 2
					continue
				}
				if trimmed[i] == '"' {
					i++
					break
				}
				i++
			}
			continue
		}
		if ch == '\'' {
			i++
			for i < len(trimmed) && trimmed[i] != '\'' {
				i++
			}
			if i < len(trimmed) {
				i++
			}
			continue
		}
		if ch == ']' {
			endIdx := i + 1
			if double {
				if i+1 >= len(trimmed) || trimmed[i+1] != ']' {
					return "", false
				}
				endIdx = i + 2
			}
			inner := strings.TrimSpace(trimmed[openLen:i])
			if inner == "" {
				return "", false
			}
			rest := strings.TrimSpace(trimmed[endIdx:])
			if rest != "" && !strings.HasPrefix(rest, "#") {
				return "", false
			}
			return trimmed[:endIdx], true
		}
		if ch == '#' || ch == '[' {
			return "", false
		}
		i++
	}
	return "", false
}

func scanTOMLLineState(line string, multiQuote *string, bracketDepth *int) {
	i := 0
	for i < len(line) {
		if *multiQuote != "" {
			q := *multiQuote
			if q == `"""` && line[i] == '\\' && i+1 < len(line) {
				i += 2
				continue
			}
			if strings.HasPrefix(line[i:], q) {
				*multiQuote = ""
				i += 3
				continue
			}
			i++
			continue
		}
		ch := line[i]
		if ch == '#' {
			return
		}
		if strings.HasPrefix(line[i:], `"""`) {
			*multiQuote = `"""`
			i += 3
			continue
		}
		if strings.HasPrefix(line[i:], `'''`) {
			*multiQuote = `'''`
			i += 3
			continue
		}
		if ch == '"' {
			i++
			for i < len(line) {
				if line[i] == '\\' && i+1 < len(line) {
					i += 2
					continue
				}
				if line[i] == '"' {
					i++
					break
				}
				i++
			}
			continue
		}
		if ch == '\'' {
			i++
			for i < len(line) && line[i] != '\'' {
				i++
			}
			if i < len(line) {
				i++
			}
			continue
		}
		switch ch {
		case '[':
			*bracketDepth++
		case ']':
			if *bracketDepth > 0 {
				*bracketDepth--
			}
		}
		i++
	}
}

// --- SQL outline extractor ---

func sqlOutlineEntries(content string) []string {
	toks := lexSQL(content)
	if len(toks) == 0 {
		return nil
	}
	entries := make([]string, 0, 32)
	i := 0
	for i < len(toks) && len(entries) < outlineMaxEntries {
		if toks[i].kind == tokPunct && toks[i].text == ";" {
			i++
			continue
		}
		stmtStart := i
		isCreate := toks[i].kind == tokIdent && strings.EqualFold(toks[i].text, "CREATE")
		blockDepth := 0
		for i < len(toks) {
			if isCreate && toks[i].kind == tokIdent {
				upper := strings.ToUpper(toks[i].text)
				switch upper {
				case "BEGIN":
					blockDepth++
				case "CASE":
					if blockDepth > 0 {
						blockDepth++
					}
				case "END":
					if blockDepth > 0 {
						blockDepth--
					}
				}
			}
			if toks[i].kind == tokPunct && toks[i].text == ";" && blockDepth == 0 {
				stmtEnd := i
				i++
				if isCreate {
					if entry, ok := buildSQLCreateEntry(toks[stmtStart : stmtEnd+1]); ok {
						entries = append(entries, entry)
					}
				}
				stmtStart = -1
				break
			}
			i++
		}
		if stmtStart >= 0 && isCreate && stmtStart < len(toks) {
			if entry, ok := buildSQLCreateEntry(toks[stmtStart:]); ok {
				entries = append(entries, entry)
			}
		}
	}
	return entries
}

func buildSQLCreateEntry(stmt []codeToken) (string, bool) {
	if len(stmt) < 3 {
		return "", false
	}
	k := 1
	if k+1 < len(stmt) && stmt[k].kind == tokIdent && strings.EqualFold(stmt[k].text, "OR") &&
		stmt[k+1].kind == tokIdent && strings.EqualFold(stmt[k+1].text, "REPLACE") {
		k += 2
	}
	if k < len(stmt) && stmt[k].kind == tokIdent &&
		(strings.EqualFold(stmt[k].text, "TEMP") || strings.EqualFold(stmt[k].text, "TEMPORARY")) {
		k++
	}
	virtual := false
	if k < len(stmt) && stmt[k].kind == tokIdent {
		switch strings.ToUpper(stmt[k].text) {
		case "UNIQUE", "MATERIALIZED":
			k++
		case "VIRTUAL":
			virtual = true
			k++
		}
	}
	if k >= len(stmt) || stmt[k].kind != tokIdent {
		return "", false
	}
	kind := strings.ToUpper(stmt[k].text)
	if virtual && kind != "TABLE" {
		return "", false
	}
	switch kind {
	case "TABLE", "INDEX", "VIEW", "TRIGGER", "FUNCTION":
	default:
		return "", false
	}

	sigEnd := len(stmt)
	if stmt[sigEnd-1].kind == tokPunct && stmt[sigEnd-1].text == ";" {
		sigEnd--
	}
	for m := k + 1; m < sigEnd; m++ {
		t := stmt[m]
		if kind == "TABLE" && !virtual && t.kind == tokPunct && t.text == "(" {
			sigEnd = m
			break
		}
		if t.kind == tokIdent {
			upper := strings.ToUpper(t.text)
			switch kind {
			case "TABLE":
				if upper == "AS" {
					sigEnd = m
					goto doneSQLSig
				}
			case "VIEW":
				if upper == "AS" {
					sigEnd = m
					goto doneSQLSig
				}
			case "TRIGGER":
				if upper == "BEGIN" {
					sigEnd = m
					goto doneSQLSig
				}
			case "FUNCTION":
				if upper == "AS" || upper == "BEGIN" {
					sigEnd = m
					goto doneSQLSig
				}
			case "INDEX":
				if upper == "WHERE" {
					sigEnd = m
					goto doneSQLSig
				}
			}
		}
	}
doneSQLSig:
	if sigEnd <= 0 {
		sigEnd = 1
	}
	startLine := stmt[0].line
	endLine := stmt[len(stmt)-1].endLine
	return formatOutlineEntry(startLine, endLine, joinTokenSlice(stmt, 0, sigEnd)), true
}

func tryScanSQLDollarTag(src string, i int) (string, bool) {
	if i >= len(src) || src[i] != '$' {
		return "", false
	}
	k := i + 1
	if k < len(src) && src[k] == '$' {
		return "$$", true
	}
	if k < len(src) && isASCIIIdentStart(src[k]) {
		k++
		for k < len(src) && isASCIIIdentCont(src[k]) {
			k++
		}
		if k < len(src) && src[k] == '$' {
			return src[i : k+1], true
		}
	}
	return "", false
}

func lexSQL(src string) []codeToken {
	toks := make([]codeToken, 0, len(src)/8)
	line := 1
	i := 0
	for i < len(src) {
		ch := src[i]
		if ch == ' ' || ch == '\t' || ch == '\r' {
			i++
			continue
		}
		if ch == '\n' {
			line++
			i++
			continue
		}
		if ch == '-' && i+1 < len(src) && src[i+1] == '-' {
			i += 2
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i+1 < len(src) {
				i += 2
			} else {
				i = len(src)
			}
			continue
		}
		if ch == '$' {
			if tag, ok := tryScanSQLDollarTag(src, i); ok {
				startOff, startLine := i, line
				i += len(tag)
				for i < len(src) {
					if strings.HasPrefix(src[i:], tag) {
						i += len(tag)
						break
					}
					if src[i] == '\n' {
						line++
					}
					i++
				}
				toks = append(toks, codeToken{kind: tokString, text: tag + "..." + tag, line: startLine, endLine: line, startOff: startOff, endOff: i})
				continue
			}
		}
		if ch == '\'' || ch == '"' || ch == '`' {
			startOff, startLine := i, line
			q := ch
			i++
			for i < len(src) {
				if src[i] == '\n' {
					line++
				}
				if src[i] == q {
					if i+1 < len(src) && src[i+1] == q {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			kind := tokString
			if q == '"' || q == '`' {
				kind = tokIdent
			}
			toks = append(toks, codeToken{kind: kind, text: src[startOff:i], line: startLine, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch == '[' {
			startOff, startLine := i, line
			i++
			for i < len(src) && src[i] != ']' && src[i] != '\n' {
				i++
			}
			if i < len(src) && src[i] == ']' {
				i++
			}
			toks = append(toks, codeToken{kind: tokIdent, text: src[startOff:i], line: startLine, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		r, size := utf8.DecodeRuneInString(src[i:])
		if isUnicodeIdentStart(r) {
			startOff := i
			i += size
			for i < len(src) {
				r2, sz2 := utf8.DecodeRuneInString(src[i:])
				if isUnicodeIdentCont(r2) {
					i += sz2
				} else {
					break
				}
			}
			toks = append(toks, codeToken{kind: tokIdent, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		if ch >= '0' && ch <= '9' {
			startOff := i
			for i < len(src) && (isASCIIIdentCont(src[i]) || src[i] == '.') {
				i++
			}
			toks = append(toks, codeToken{kind: tokNumber, text: src[startOff:i], line: line, endLine: line, startOff: startOff, endOff: i})
			continue
		}
		toks = append(toks, codeToken{kind: tokPunct, text: src[i : i+1], line: line, endLine: line, startOff: i, endOff: i + 1})
		i++
	}
	return toks
}
