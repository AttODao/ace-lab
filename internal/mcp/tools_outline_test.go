package mcp

import (
	"fmt"
	"strings"
	"testing"
)

func parseOutlineLines(t *testing.T, out string) (string, []string) {
	t.Helper()
	lines := strings.Split(out, "\n")
	if len(lines) == 0 {
		t.Fatalf("empty outline output")
	}
	return lines[0], lines[1:]
}

func assertOutlineEntries(t *testing.T, path, content, wantHeader string, wantEntries []string) {
	t.Helper()
	out, err := buildOutline(path, content)
	if err != nil {
		t.Fatalf("buildOutline(%q) unexpected error: %v", path, err)
	}
	gotHeader, gotEntries := parseOutlineLines(t, out)
	if gotHeader != wantHeader {
		t.Fatalf("buildOutline(%q) header:\n got: %q\nwant: %q\nfull:\n%s", path, gotHeader, wantHeader, out)
	}
	if len(gotEntries) != len(wantEntries) {
		t.Fatalf("buildOutline(%q) entry count = %d, want %d\n got:\n%s\nwant:\n%s",
			path, len(gotEntries), len(wantEntries), strings.Join(gotEntries, "\n"), strings.Join(wantEntries, "\n"))
	}
	for i := range wantEntries {
		if gotEntries[i] != wantEntries[i] {
			t.Fatalf("buildOutline(%q) entry[%d]:\n got: %q\nwant: %q\nfull:\n%s",
				path, i, gotEntries[i], wantEntries[i], out)
		}
	}
}

func TestBuildOutlineGoAndMarkdownPreserved(t *testing.T) {
	goSrc := strings.Join([]string{
		"package demo",
		"",
		"import \"fmt\"",
		"",
		"type Svc struct {",
		"\tName string",
		"}",
		"",
		"const (",
		"\tA = 1",
		"\tB = 2",
		")",
		"",
		"func (s *Svc) Hello() string {",
		"\treturn fmt.Sprintf(\"hi %s\", s.Name)",
		"}",
		"",
	}, "\n")
	assertOutlineEntries(t, "demo.go", goSrc, "outline demo.go: package demo, imports=1, lines=16", []string{
		"5..7 type Svc struct",
		"9..12 const A, B",
		"14..16 func (*Svc) Hello() string",
	})

	// Negative case: invalid Go syntax returns parse error.
	if _, err := buildOutline("broken.go", "package demo\nfunc (\n"); err == nil {
		t.Fatalf("buildOutline(broken.go) succeeded, want parse error")
	}

	mdSrc := strings.Join([]string{
		"# Title",
		"body",
		"## Section A",
		"text",
		"### Sub",
		"",
	}, "\n")
	assertOutlineEntries(t, "README.md", mdSrc, "outline README.md: lines=5", []string{
		"1..1 # Title",
		"3..3 ## Section A",
		"5..5 ### Sub",
	})
	assertOutlineEntries(t, "GUIDE.markdown", "# Top\n", "outline GUIDE.markdown: lines=1", []string{
		"1..1 # Top",
	})
}

func TestBuildOutlineTypeScriptAndJavaScript(t *testing.T) {
	tsSrc := strings.Join([]string{
		"// function FakeInComment() {}",
		"/* class FakeInBlock { method() {} } */",
		"export interface Config {",
		"  url: string;",
		"  retries: number;",
		"}",
		"",
		"export type Result<T> =",
		"  | { ok: true; value: T }",
		"  | { ok: false; error: string };",
		"",
		"export const enum Mode {",
		"  Fast = 1,",
		"  Safe = 2,",
		"}",
		"",
		"export namespace Util {",
		"  export async function fetchData(id: string): Promise<string> {",
		"    const msg = `id=${id} { not a brace }`;",
		"    const re = /foo{1,2}\\/bar/g;",
		"    return msg + re.source;",
		"  }",
		"}",
		"",
		"export class Worker {",
		"  constructor(private cfg: Config) {",
		"    this.cfg = cfg;",
		"  }",
		"  static async run(x: number): Promise<void> {",
		"    if (x > 0) {",
		"      return;",
		"    }",
		"  }",
		"  #secret(v: string) {",
		"    return v;",
		"  }",
		"  onDone = (ok: boolean) => {",
		"    return ok;",
		"  };",
		"}",
		"",
		"export const double = (n: number): number => n * 2",
		"const make = function (s: string) {",
		"  return s;",
		"};",
		"export default async function main() {",
		"  return double(2);",
		"}",
		"",
	}, "\n")

	assertOutlineEntries(t, "worker.ts", tsSrc, "outline worker.ts: lines=48", []string{
		"3..6 export interface Config",
		"8..10 export type Result<T> = | { ok: true; value: T } | { ok: false; error: string }",
		"12..15 export const enum Mode",
		"17..23 export namespace Util",
		"18..22 export async function fetchData(id: string): Promise<string>",
		"25..40 export class Worker",
		"26..28 constructor(private cfg: Config)",
		"29..33 static async run(x: number): Promise<void>",
		"34..36 #secret(v: string)",
		"37..39 onDone = (ok: boolean) =>",
		"42..42 export const double = (n: number): number =>",
		"43..45 const make = function (s: string)",
		"46..48 export default async function main()",
	})

	// Verify all JS/TS extensions dispatch to the same extractor.
	jsSrc := "export const add = (a, b) => {\n  return a + b;\n}\n"
	for _, ext := range []string{".tsx", ".js", ".jsx", ".mjs", ".cjs"} {
		path := "app" + ext
		assertOutlineEntries(t, path, jsSrc, "outline "+path+": lines=3", []string{
			"1..3 export const add = (a, b) =>",
		})
	}
}

func TestBuildOutlineRust(t *testing.T) {
	rsSrc := strings.Join([]string{
		"// fn fake_in_comment() {}",
		"/* outer /* nested fn fake() {} */ still comment */",
		"pub const MAX_ITEMS: usize = 64;",
		"static GLOBAL_TAG: &str = r#\"struct Fake { a: i32 }\"#;",
		"pub type BoxErr = Box<dyn std::error::Error>;",
		"",
		"macro_rules! log_line {",
		"    ($msg:expr) => {",
		"        println!(\"{}\", $msg);",
		"    };",
		"}",
		"",
		"pub mod inner {",
		"    #[derive(Debug, Clone)]",
		"    pub struct Packet<'a> {",
		"        pub data: &'a str,",
		"        pub open: char,",
		"    }",
		"",
		"    pub enum State {",
		"        Idle,",
		"        Busy(u32),",
		"    }",
		"",
		"    pub trait Handler {",
		"        fn handle<'a>(&self, p: &'a Packet<'a>) -> bool;",
		"    }",
		"",
		"    impl<'a> Packet<'a> {",
		"        pub async unsafe fn parse(raw: &'a str) -> Option<Self> {",
		"            let ch = '{';",
		"            let _q = '\\'';",
		"            Some(Self { data: raw, open: ch })",
		"        }",
		"        pub const fn is_empty(&self) -> bool {",
		"            self.data.is_empty()",
		"        }",
		"    }",
		"}",
		"",
	}, "\n")

	assertOutlineEntries(t, "lib.rs", rsSrc, "outline lib.rs: lines=39", []string{
		"3..3 pub const MAX_ITEMS: usize = 64",
		`4..4 static GLOBAL_TAG: &str = "..."`,
		"5..5 pub type BoxErr = Box<dyn std::error::Error>",
		"7..11 macro_rules! log_line",
		"13..39 pub mod inner",
		"15..18 pub struct Packet<'a>",
		"20..23 pub enum State",
		"25..27 pub trait Handler",
		"26..26 fn handle<'a>(&self, p: &'a Packet<'a>) -> bool",
		"29..38 impl<'a> Packet<'a>",
		"30..34 pub async unsafe fn parse(raw: &'a str) -> Option<Self>",
		"35..37 pub const fn is_empty(&self) -> bool",
	})
}

func TestBuildOutlinePython(t *testing.T) {
	pySrc := strings.Join([]string{
		"# def fake_comment(): pass",
		"class Engine:",
		`    """`,
		"    def fake_in_docstring():",
		"        pass",
		`    """`,
		"    def __init__(self, name: str) -> None:",
		"        self.name = name",
		"",
		"    async def run(",
		"        self,",
		"        limit: int = 10,",
		"    ) -> dict[str, int]:",
		"        def helper(x: int) -> int:",
		"            return x + 1",
		"        total = (",
		"            helper(limit)",
		"        )",
		"        return {'total': total}",
		"",
		"# trailing comment before next function",
		"def stub():",
		`    """Only a docstring."""`,
		"",
		"def noop(): pass",
		"",
		"def tail(x):",
		"    return x",
		"",
	}, "\n")

	assertOutlineEntries(t, "engine.py", pySrc, "outline engine.py: lines=28", []string{
		"2..19 class Engine:",
		"7..8 def __init__(self, name: str) -> None:",
		"10..19 async def run( self, limit: int = 10, ) -> dict[str, int]:",
		"14..15 def helper(x: int) -> int:",
		"22..23 def stub():",
		"25..25 def noop():",
		"27..28 def tail(x):",
	})
}

func TestBuildOutlineCAndCPP(t *testing.T) {
	cppSrc := strings.Join([]string{
		"#include <vector>",
		"#define IGNORE_MACRO(x) \\",
		"    struct FakeMacro { int y; };",
		"// class FakeComment {};",
		"const char *raw = R\"(",
		"class FakeRawString {};",
		")\";",
		"",
		"using namespace std;",
		"using ByteVec = std::vector<unsigned char>;",
		"typedef struct Point {",
		"    int x;",
		"    int y;",
		"} Point_t;",
		"",
		"union Value {",
		"    int i;",
		"    double d;",
		"};",
		"",
		"enum class Color {",
		"    Red,",
		"    Blue",
		"};",
		"",
		"namespace core {",
		"template <typename T>",
		"class Box {",
		"public:",
		"    Box(T v) : val_(v) {}",
		"    T get() const {",
		"        return val_;",
		"    }",
		"private:",
		"    T val_;",
		"};",
		"",
		"template <typename T>",
		"T add(T a, T b) {",
		"    return a + b;",
		"}",
		"}",
		"",
		"extern \"C\" {",
		"struct Point *make_point(int x, int y) {",
		"    return nullptr;",
		"}",
		"}",
		"",
	}, "\n")

	assertOutlineEntries(t, "core.hpp", cppSrc, "outline core.hpp: lines=48", []string{
		"10..10 using ByteVec = std::vector<unsigned char>",
		"11..14 typedef struct Point { ... } Point_t",
		"16..19 union Value",
		"21..24 enum class Color",
		"26..42 namespace core",
		"27..36 template <typename T> class Box",
		"30..30 Box(T v): val_(v)",
		"31..33 T get() const",
		"38..41 template <typename T> T add(T a, T b)",
		"45..47 struct Point *make_point(int x, int y)",
	})

	cSrc := "struct Pair {\n  int a;\n};\nint sum(int a, int b) {\n  return a + b;\n}\n"
	for _, ext := range []string{".c", ".h", ".cc", ".cpp", ".cxx", ".hh"} {
		path := "mod" + ext
		assertOutlineEntries(t, path, cSrc, "outline "+path+": lines=6", []string{
			"1..3 struct Pair",
			"4..6 int sum(int a, int b)",
		})
	}
}

func TestBuildOutlineNix(t *testing.T) {
	nixSrc := strings.Join([]string{
		"# flake comment",
		"{",
		`  description = "demo flake";`,
		"",
		"  inputs = {",
		`    nixpkgs.url = "github:example/nixpkgs";`,
		"  };",
		"",
		"  outputs = { self, nixpkgs, ... }:",
		"    let",
		"      mkPkg = pkgs: {",
		`        script = ''`,
		"          fake = { a = 1; };",
		`        '';`,
		"      };",
		"      ver = \"1.${toString { a = 2; }}\";",
		"    in",
		"    {",
		"      packages = {",
		"        default = mkPkg nixpkgs;",
		"      };",
		"      nixosModules = {",
		"        service = ./module.nix;",
		"      };",
		"    };",
		"}",
		"",
	}, "\n")

	assertOutlineEntries(t, "flake.nix", nixSrc, "outline flake.nix: lines=26", []string{
		`3..3 description = "demo flake"`,
		"5..7 inputs = { ... }",
		`6..6 nixpkgs.url = "github:example/nixpkgs"`,
		"9..25 outputs = { self, nixpkgs, ... }:",
		"11..15 mkPkg = pkgs:",
		`16..16 ver = "1.${toString { a = 2; }}"`,
		"19..21 packages = { ... }",
		"20..20 default = mkPkg nixpkgs",
		"22..24 nixosModules = { ... }",
		"23..23 service = ./module.nix",
	})
}

func TestBuildOutlineTOML(t *testing.T) {
	tomlSrc := strings.Join([]string{
		"# [fake.in.comment]",
		"[server]",
		`host = "127.0.0.1"`,
		`banner = """`,
		"[not.a.table]",
		`"""`,
		"ports = [",
		"  [80, 443],",
		"]",
		"",
		"# comment for next section",
		"[[workers]] # trailing comment",
		`name = "alpha"`,
		`raw = '''`,
		"[[also_not_a_table]]",
		`'''`,
		"",
		"[[workers]]",
		`name = "beta"`,
		"",
		"[empty_section]",
		"",
	}, "\n")

	assertOutlineEntries(t, "config.toml", tomlSrc, "outline config.toml: lines=21", []string{
		"2..9 [server]",
		"12..16 [[workers]]",
		"18..19 [[workers]]",
		"21..21 [empty_section]",
	})
}

func TestBuildOutlineSQL(t *testing.T) {
	sqlSrc := strings.Join([]string{
		"-- CREATE TABLE fake_line_comment (id INT);",
		"/* CREATE VIEW fake_block_comment AS SELECT 1; */",
		"CREATE TABLE IF NOT EXISTS sessions (",
		"    id TEXT PRIMARY KEY,",
		"    title TEXT NOT NULL",
		");",
		"",
		"CREATE UNIQUE INDEX idx_sessions_title",
		"    ON sessions (title)",
		"    WHERE title != '';",
		"",
		"CREATE OR REPLACE TEMP VIEW active_sessions AS",
		"    SELECT id FROM sessions;",
		"",
		"CREATE VIRTUAL TABLE facts_fts USING fts5(content);",
		"",
		"CREATE TRIGGER trg_sessions_insert AFTER INSERT ON sessions",
		"BEGIN",
		"    INSERT INTO audit(msg) VALUES (",
		"        CASE WHEN NEW.title = '' THEN 'empty' ELSE NEW.title END",
		"    );",
		"    UPDATE stats SET n = n + 1;",
		"END;",
		"",
		"CREATE OR REPLACE FUNCTION add_nums(a INT, b INT) RETURNS INT AS $body$",
		"BEGIN",
		"    -- CREATE TABLE fake_inside_dollar (x INT);",
		"    RETURN a + b;",
		"END;",
		"$body$ LANGUAGE plpgsql;",
		"",
		"CREATE TABLE trailing_no_semi (",
		"    id INT",
		")",
		"",
	}, "\n")

	assertOutlineEntries(t, "schema.sql", sqlSrc, "outline schema.sql: lines=34", []string{
		"3..6 CREATE TABLE IF NOT EXISTS sessions",
		"8..10 CREATE UNIQUE INDEX idx_sessions_title ON sessions(title)",
		"12..13 CREATE OR REPLACE TEMP VIEW active_sessions",
		"15..15 CREATE VIRTUAL TABLE facts_fts USING fts5(content)",
		"17..23 CREATE TRIGGER trg_sessions_insert AFTER INSERT ON sessions",
		"25..30 CREATE OR REPLACE FUNCTION add_nums(a INT, b INT) RETURNS INT",
		"32..34 CREATE TABLE trailing_no_semi",
	})
}

func TestBuildOutlineBoundariesAndCaps(t *testing.T) {
	// Empty files across languages yield "(no structural symbols)" with lines=0.
	for _, name := range []string{"empty.ts", "empty.rs", "empty.py", "empty.cpp", "empty.nix", "empty.toml", "empty.sql", "empty.md"} {
		assertOutlineEntries(t, name, "", "outline "+name+": lines=0", []string{"(no structural symbols)"})
	}

	// Comment-only files yield "(no structural symbols)" with exact line count.
	assertOutlineEntries(t, "comments.py", "# only comment\n# line 2\n", "outline comments.py: lines=2", []string{"(no structural symbols)"})

	// CRLF handling preserves exact 1-based line ranges.
	crlfPy := "def a():\r\n    return 1\r\n\r\ndef b():\r\n    return 2\r\n"
	assertOutlineEntries(t, "win.py", crlfPy, "outline win.py: lines=5", []string{
		"1..2 def a():",
		"4..5 def b():",
	})

	// outlineMaxEntries cap (400) enforced deterministically.
	var many strings.Builder
	for i := 0; i < outlineMaxEntries+25; i++ {
		fmt.Fprintf(&many, "function fn_%03d() { return %d; }\n", i, i)
	}
	out, err := buildOutline("many.js", many.String())
	if err != nil {
		t.Fatalf("buildOutline(many.js): %v", err)
	}
	_, entries := parseOutlineLines(t, out)
	if len(entries) != outlineMaxEntries {
		t.Fatalf("many.js entries = %d, want cap %d", len(entries), outlineMaxEntries)
	}
	if entries[0] != "1..1 function fn_000()" {
		t.Fatalf("entries[0] = %q, want %q", entries[0], "1..1 function fn_000()")
	}
	wantLast := fmt.Sprintf("%d..%d function fn_%03d()", outlineMaxEntries, outlineMaxEntries, outlineMaxEntries-1)
	if entries[len(entries)-1] != wantLast {
		t.Fatalf("entries[last] = %q, want %q", entries[len(entries)-1], wantLast)
	}

	// outlineMaxSignatureRunes cap (200 runes + "...") enforced on long UTF-8 signature.
	longParam := strings.Repeat("α", outlineMaxSignatureRunes+40)
	longTS := fmt.Sprintf("export function longName(%s: string) {\n  return 1;\n}\n", longParam)
	outLong, err := buildOutline("long.ts", longTS)
	if err != nil {
		t.Fatalf("buildOutline(long.ts): %v", err)
	}
	_, longEntries := parseOutlineLines(t, outLong)
	if len(longEntries) != 1 {
		t.Fatalf("long.ts entries = %d, want 1", len(longEntries))
	}
	if !strings.HasPrefix(longEntries[0], "1..3 export function longName(") || !strings.HasSuffix(longEntries[0], "...") {
		t.Fatalf("long.ts truncated entry unexpected: %q", longEntries[0])
	}
	sigPart := strings.TrimPrefix(longEntries[0], "1..3 ")
	if gotRunes := len([]rune(sigPart)); gotRunes != outlineMaxSignatureRunes+3 {
		t.Fatalf("truncated signature rune count = %d, want %d", gotRunes, outlineMaxSignatureRunes+3)
	}

	// Malformed / unbalanced inputs never panic and still produce bounded output.
	for name, src := range map[string]string{
		"unclosed.ts":   "export class Broken {\n  foo() {\n    const s = `unterminated ${",
		"unclosed.rs":   "pub fn broken() {\n    let s = r#\"unterminated",
		"unclosed.cpp":  "namespace x {\n  void f() {\n    /* unterminated",
		"unclosed.nix":  "{ a = { b = ''unterminated",
		"unclosed.toml": "[sec]\nx = \"\"\"\nunterminated",
		"unclosed.sql":  "CREATE TABLE broken (\n  id TEXT DEFAULT 'unterminated",
	} {
		got, gerr := buildOutline(name, src)
		if gerr != nil {
			t.Fatalf("buildOutline(%q) unexpected error: %v", name, gerr)
		}
		if !strings.HasPrefix(got, "outline "+name+":") {
			t.Fatalf("buildOutline(%q) missing header: %q", name, got)
		}
	}
}
