package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/edit"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/policy"
)

// contractModulePath is the module path declared in go.mod; every internal import
// is matched against it when building the layer graph.
const contractModulePath = "github.com/AttODao/ace-lab"

// contractAgentsMaxLines is the hard line ceiling for the Tier-0 router document.
const contractAgentsMaxLines = 150

// contractStaleToolNames are legacy or never-registered MCP tool names that must
// not survive anywhere in the normative documentation set.
var contractStaleToolNames = []string{
	"ace_flow_show",
	"ace_swarm_show",
	"ace_flow_ack",
	"ace_admin_",
}

// contractPartIHostnames are deployment-specific host identifiers that must never
// appear in Part I generic documentation.
var contractPartIHostnames = []string{
	"attofort",
	"attodesk",
	"attobox",
	"attolap",
	"attopad",
	"attodao.cc",
}

// contractRepoRoot resolves the repository root from the cmd/ace-lab test package.
func contractRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(root, "go.mod")); serr != nil {
		t.Fatalf("repo root %s has no go.mod: %v", root, serr)
	}
	return root
}

// readContractDoc loads one repository-relative document and fails on error.
func readContractDoc(t *testing.T, root, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(raw)
}

// splitTableRow splits a markdown pipe row into trimmed cells.
func splitTableRow(line string) []string {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "|") {
		return nil
	}
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")
	parts := strings.Split(trimmed, "|")
	cells := make([]string, 0, len(parts))
	for _, part := range parts {
		cells = append(cells, strings.TrimSpace(part))
	}
	return cells
}

// isTableSeparator reports whether every cell is a markdown separator cell.
func isTableSeparator(cells []string) bool {
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		if cell == "" {
			return false
		}
		for _, r := range cell {
			if r != '-' && r != ':' {
				return false
			}
		}
	}
	return true
}

// markdownTableRows returns the body rows of the first pipe table found under the
// heading whose text contains headingNeedle. Header and separator rows are dropped.
func markdownTableRows(doc, headingNeedle string) [][]string {
	lines := strings.Split(doc, "\n")
	start := -1
	for i, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if !strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(strings.ReplaceAll(trimmed, "`", ""), headingNeedle) {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return nil
	}
	var rows [][]string
	headerSeen := false
	separatorSeen := false
	for _, ln := range lines[start:] {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "#") {
			break
		}
		if !strings.HasPrefix(trimmed, "|") {
			if separatorSeen {
				break
			}
			continue
		}
		cells := splitTableRow(trimmed)
		if len(cells) == 0 {
			continue
		}
		if isTableSeparator(cells) {
			separatorSeen = true
			continue
		}
		if !separatorSeen {
			headerSeen = true
			continue
		}
		rows = append(rows, cells)
	}
	if !headerSeen {
		return nil
	}
	return rows
}

// sortedStringKeys returns the map keys in deterministic ascending order.
func sortedStringKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// parseAgentsLayerList parses the compact `- `L<n>`: `pkg`, ...` layer list that
// AGENTS.md mirrors from the Tier-1 architecture contract.
func parseAgentsLayerList(t *testing.T, doc string) map[int]map[string]bool {
	t.Helper()
	lineRe := regexp.MustCompile("^- `L(\\d+)`: (.+)$")
	out := make(map[int]map[string]bool)
	for _, line := range strings.Split(doc, "\n") {
		match := lineRe.FindStringSubmatch(strings.TrimSpace(line))
		if match == nil {
			continue
		}
		layer, err := strconv.Atoi(match[1])
		if err != nil {
			t.Fatalf("AGENTS.md: parse layer %q: %v", match[1], err)
		}
		if out[layer] != nil {
			t.Fatalf("AGENTS.md: layer L%d listed twice", layer)
		}
		names := make(map[string]bool)
		for _, token := range strings.Split(match[2], ",") {
			name := strings.Trim(strings.TrimSpace(token), "`")
			if name == "" {
				t.Fatalf("AGENTS.md: empty package name at L%d", layer)
			}
			if names[name] {
				t.Fatalf("AGENTS.md: package %q listed twice at L%d", name, layer)
			}
			names[name] = true
		}
		out[layer] = names
	}
	if len(out) == 0 {
		t.Fatal("AGENTS.md: no compact layer list lines found")
	}
	return out
}

// sortedLayerKeys returns the keys of a package->layer map in ascending order.
func sortedLayerKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// sortedImportKeys returns the keys of a package->imports map in ascending order.
func sortedImportKeys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// dedupeSorted returns the unique values of in sorted ascending.
func dedupeSorted(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// scanModulePackages walks cmd/ and internal/ and returns every non-test Go package
// (keyed by repo-relative path, e.g. "internal/db") plus its direct internal imports
// in the same repo-relative form.
func scanModulePackages(t *testing.T, root string) (map[string]bool, map[string][]string) {
	t.Helper()
	pkgs := make(map[string]bool)
	imports := make(map[string][]string)
	fset := token.NewFileSet()
	for _, top := range []string{"cmd", "internal"} {
		base := filepath.Join(root, top)
		walkErr := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				return nil
			}
			entries, rerr := os.ReadDir(path)
			if rerr != nil {
				return rerr
			}
			var goFiles []string
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				name := entry.Name()
				if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
					continue
				}
				goFiles = append(goFiles, filepath.Join(path, name))
			}
			if len(goFiles) == 0 {
				return nil
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			relSlash := filepath.ToSlash(rel)
			pkgs[relSlash] = true
			for _, gf := range goFiles {
				file, perr := parser.ParseFile(fset, gf, nil, parser.ImportsOnly)
				if perr != nil {
					return fmt.Errorf("parse %s: %w", gf, perr)
				}
				for _, imp := range file.Imports {
					value, uerr := strconv.Unquote(imp.Path.Value)
					if uerr != nil {
						return fmt.Errorf("unquote import in %s: %w", gf, uerr)
					}
					if !strings.HasPrefix(value, contractModulePath+"/") {
						continue
					}
					imports[relSlash] = append(imports[relSlash], strings.TrimPrefix(value, contractModulePath+"/"))
				}
			}
			return nil
		})
		if walkErr != nil {
			t.Fatalf("walk %s: %v", top, walkErr)
		}
	}
	return pkgs, imports
}

// TestArchitectureLayerContractParity asserts that the layer table in
// docs/contracts/architecture-layers.md matches the real package graph 1:1 and that
// every internal import flows strictly downward.
func TestArchitectureLayerContractParity(t *testing.T) {
	root := contractRepoRoot(t)
	doc := readContractDoc(t, root, "docs/contracts/architecture-layers.md")

	rows := markdownTableRows(doc, "Layer Table")
	if len(rows) == 0 {
		t.Fatal("architecture-layers.md: Layer Table rows not found")
	}
	docLayers := make(map[string]int, len(rows))
	for _, cells := range rows {
		if len(cells) < 4 {
			t.Fatalf("architecture-layers.md: layer row has %d cells, want 4: %v", len(cells), cells)
		}
		layerLabel := strings.TrimSpace(cells[0])
		if !strings.HasPrefix(layerLabel, "L") {
			t.Fatalf("architecture-layers.md: layer cell %q is not of the form L<n>", layerLabel)
		}
		layer, err := strconv.Atoi(strings.TrimPrefix(layerLabel, "L"))
		if err != nil {
			t.Fatalf("architecture-layers.md: parse layer %q: %v", layerLabel, err)
		}
		pkg := strings.Trim(strings.TrimSpace(cells[1]), "`")
		if pkg == "" {
			t.Fatalf("architecture-layers.md: empty package cell in row %v", cells)
		}
		if prev, dup := docLayers[pkg]; dup {
			t.Fatalf("architecture-layers.md: package %q listed twice (L%d and L%d)", pkg, prev, layer)
		}
		docLayers[pkg] = layer
	}

	declaredCount := -1
	countRe := regexp.MustCompile(`Non-test Go packages covered:\s+\*\*(\d+)\*\*`)
	if m := countRe.FindStringSubmatch(doc); m != nil {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("architecture-layers.md: parse declared package count %q: %v", m[1], err)
		}
		declaredCount = n
	}
	if declaredCount < 0 {
		t.Fatal("architecture-layers.md: declared package count line not found")
	}
	if declaredCount != len(docLayers) {
		t.Errorf("architecture-layers.md: declared %d packages but the Layer Table lists %d", declaredCount, len(docLayers))
	}

	codePkgs, imports := scanModulePackages(t, root)
	if len(codePkgs) != len(docLayers) {
		t.Errorf("package count mismatch: repo has %d non-test packages, contract lists %d", len(codePkgs), len(docLayers))
	}
	for _, pkg := range sortedStringKeys(codePkgs) {
		if _, ok := docLayers[pkg]; !ok {
			t.Errorf("architecture-layers.md: missing layer row for repo package %q", pkg)
		}
	}
	for _, pkg := range sortedLayerKeys(docLayers) {
		if !codePkgs[pkg] {
			t.Errorf("architecture-layers.md: layer row %q has no matching non-test package under cmd/ or internal/", pkg)
		}
	}

	// AGENTS.md mirrors the layer table in compact form, so it must not drift either.
	wantByLayer := make(map[int]map[string]bool)
	for pkg, layer := range docLayers {
		if wantByLayer[layer] == nil {
			wantByLayer[layer] = make(map[string]bool)
		}
		wantByLayer[layer][strings.TrimPrefix(pkg, "internal/")] = true
	}
	agentsLayers := parseAgentsLayerList(t, readContractDoc(t, root, "AGENTS.md"))
	for layer := 0; layer <= 8; layer++ {
		want := wantByLayer[layer]
		got := agentsLayers[layer]
		for _, name := range sortedStringKeys(want) {
			if !got[name] {
				t.Errorf("AGENTS.md: layer list is missing %q at L%d", name, layer)
			}
		}
		for _, name := range sortedStringKeys(got) {
			if !want[name] {
				t.Errorf("AGENTS.md: layer list assigns %q to L%d, which the Tier-1 contract does not", name, layer)
			}
		}
	}

	edgeCount := 0
	for _, importer := range sortedImportKeys(imports) {
		importerLayer, ok := docLayers[importer]
		if !ok {
			continue
		}
		for _, dep := range dedupeSorted(imports[importer]) {
			depLayer, depOK := docLayers[dep]
			if !depOK {
				t.Errorf("architecture-layers.md: %q imports %q which has no layer row", importer, dep)
				continue
			}
			edgeCount++
			if importerLayer <= depLayer {
				t.Errorf("layer violation: %s (L%d) imports %s (L%d); internal imports must flow strictly downward",
					importer, importerLayer, dep, depLayer)
			}
		}
	}
	if edgeCount == 0 {
		t.Fatal("architecture-layers.md: no internal import edges were found; the layer check would be vacuous")
	}
	t.Logf("architecture parity: %d packages, %d internal import edges", len(codePkgs), edgeCount)
}

// parseMigrationSourceEntries extracts the (version -> name) pairs declared in the
// dbMigrations slice of internal/db/db.go, which is the single source the migration
// ledger documents.
func parseMigrationSourceEntries(t *testing.T, root string) map[int]string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filepath.Join(root, "internal", "db", "db.go"), nil, 0)
	if err != nil {
		t.Fatalf("parse internal/db/db.go: %v", err)
	}
	out := make(map[int]string)
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if name.Name != "dbMigrations" || i >= len(spec.Values) {
				continue
			}
			composite, ok := spec.Values[i].(*ast.CompositeLit)
			if !ok {
				t.Fatalf("internal/db/db.go: dbMigrations is not a composite literal")
			}
			found = true
			for _, elt := range composite.Elts {
				entry, ok := elt.(*ast.CompositeLit)
				if !ok {
					continue
				}
				version := -1
				migName := ""
				for _, field := range entry.Elts {
					kv, ok := field.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					key, ok := kv.Key.(*ast.Ident)
					if !ok {
						continue
					}
					switch key.Name {
					case "version":
						lit, ok := kv.Value.(*ast.BasicLit)
						if !ok || lit.Kind != token.INT {
							t.Fatalf("internal/db/db.go: migration version is not an integer literal")
						}
						parsed, cerr := strconv.Atoi(lit.Value)
						if cerr != nil {
							t.Fatalf("internal/db/db.go: parse migration version %q: %v", lit.Value, cerr)
						}
						version = parsed
					case "name":
						lit, ok := kv.Value.(*ast.BasicLit)
						if !ok || lit.Kind != token.STRING {
							t.Fatalf("internal/db/db.go: migration name is not a string literal")
						}
						unquoted, uerr := strconv.Unquote(lit.Value)
						if uerr != nil {
							t.Fatalf("internal/db/db.go: unquote migration name %q: %v", lit.Value, uerr)
						}
						migName = unquoted
					}
				}
				if version >= 0 && migName != "" {
					out[version] = migName
				}
			}
		}
		return true
	})
	if !found {
		t.Fatal("internal/db/db.go: dbMigrations slice not found")
	}
	return out
}

// sortedIntKeys returns the map keys in deterministic ascending order.
func sortedIntKeys(m map[int]string) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

// TestSchemaLedgerContractParity asserts that docs/contracts/schema-ledger.md matches
// the live database: CurrentSchemaVersion, every applied migration, and the exact set
// of core.db tables.
func TestSchemaLedgerContractParity(t *testing.T) {
	root := contractRepoRoot(t)
	doc := readContractDoc(t, root, "docs/contracts/schema-ledger.md")

	versionRe := regexp.MustCompile(`CurrentSchemaVersion\s*=\s*(\d+)`)
	versionMatch := versionRe.FindStringSubmatch(doc)
	if versionMatch == nil {
		t.Fatal("schema-ledger.md: CurrentSchemaVersion line not found")
	}
	docVersion, err := strconv.Atoi(versionMatch[1])
	if err != nil {
		t.Fatalf("schema-ledger.md: parse CurrentSchemaVersion %q: %v", versionMatch[1], err)
	}
	if docVersion != db.CurrentSchemaVersion {
		t.Errorf("CurrentSchemaVersion mismatch: contract says %d, internal/db says %d", docVersion, db.CurrentSchemaVersion)
	}

	// AGENTS.md is the Tier-0 router and documents the same schema version twice (the SQLite
	// invariant bullet and the routing table); both must track db.CurrentSchemaVersion so the
	// entry point can never drift behind an applied migration again.
	agentsDoc := readContractDoc(t, root, "AGENTS.md")
	agentsVersionMatch := versionRe.FindStringSubmatch(agentsDoc)
	if agentsVersionMatch == nil {
		t.Fatal("AGENTS.md: CurrentSchemaVersion line not found")
	}
	agentsVersion, aerr := strconv.Atoi(agentsVersionMatch[1])
	if aerr != nil {
		t.Fatalf("AGENTS.md: parse CurrentSchemaVersion %q: %v", agentsVersionMatch[1], aerr)
	}
	if agentsVersion != db.CurrentSchemaVersion {
		t.Errorf("AGENTS.md CurrentSchemaVersion = %d, internal/db says %d", agentsVersion, db.CurrentSchemaVersion)
	}
	migrationsRangeRe := regexp.MustCompile("migrations\\s+`v1\\.\\.v(\\d+)`")
	rangeMatches := migrationsRangeRe.FindAllStringSubmatch(agentsDoc, -1)
	if len(rangeMatches) == 0 {
		t.Fatal("AGENTS.md: migrations `v1..v<N>` range not found")
	}
	for _, match := range rangeMatches {
		rangeVersion, rerr := strconv.Atoi(match[1])
		if rerr != nil {
			t.Fatalf("AGENTS.md: parse migrations range v1..v%s: %v", match[1], rerr)
		}
		if rangeVersion != db.CurrentSchemaVersion {
			t.Errorf("AGENTS.md documents migrations v1..v%d, internal/db is at v1..v%d",
				rangeVersion, db.CurrentSchemaVersion)
		}
	}

	migRows := markdownTableRows(doc, "Migration Ledger")
	if len(migRows) == 0 {
		t.Fatal("schema-ledger.md: Migration Ledger rows not found")
	}
	docMigrations := make(map[int]string, len(migRows))
	for _, cells := range migRows {
		if len(cells) < 3 {
			t.Fatalf("schema-ledger.md: migration row has %d cells, want 3: %v", len(cells), cells)
		}
		label := strings.TrimSpace(cells[0])
		if !strings.HasPrefix(label, "v") {
			t.Fatalf("schema-ledger.md: migration version cell %q is not of the form v<n>", label)
		}
		version, cerr := strconv.Atoi(strings.TrimPrefix(label, "v"))
		if cerr != nil {
			t.Fatalf("schema-ledger.md: parse migration version %q: %v", label, cerr)
		}
		name := strings.Trim(strings.TrimSpace(cells[1]), "`")
		if name == "" {
			t.Fatalf("schema-ledger.md: empty migration name in row %v", cells)
		}
		if prev, dup := docMigrations[version]; dup {
			t.Fatalf("schema-ledger.md: migration v%d listed twice (%q and %q)", version, prev, name)
		}
		docMigrations[version] = name
	}

	wantTables := make(map[string]bool)
	lazyTables := make(map[string]bool)
	tableRows := markdownTableRows(doc, "core.db Table Ledger")
	if len(tableRows) == 0 {
		t.Fatal("schema-ledger.md: core.db Table Ledger rows not found")
	}
	for _, cells := range tableRows {
		if len(cells) < 3 {
			t.Fatalf("schema-ledger.md: table row has %d cells, want 3: %v", len(cells), cells)
		}
		name := strings.Trim(strings.TrimSpace(cells[0]), "`")
		if name == "" {
			t.Fatalf("schema-ledger.md: empty table name in row %v", cells)
		}
		if strings.HasPrefix(strings.TrimSpace(cells[1]), "lazy") {
			lazyTables[name] = true
			continue
		}
		if wantTables[name] {
			t.Fatalf("schema-ledger.md: table %q listed twice", name)
		}
		wantTables[name] = true
	}

	ctx := context.Background()
	dir := t.TempDir()
	blobStore, err := blobs.NewStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	appliedVersions, err := queryMigrationVersions(ctx, store)
	if err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if len(appliedVersions) != len(docMigrations) {
		t.Errorf("schema_migrations row count %d != contract migration count %d", len(appliedVersions), len(docMigrations))
	}
	for i, version := range appliedVersions {
		if want := i + 1; version != want {
			t.Errorf("schema_migrations row %d has version %d, want %d", i+1, version, want)
		}
		if _, ok := docMigrations[version]; !ok {
			t.Errorf("schema_migrations contains v%d which the contract ledger does not document", version)
		}
	}
	for _, version := range sortedIntKeys(docMigrations) {
		if version > db.CurrentSchemaVersion {
			t.Errorf("schema-ledger.md documents v%d above CurrentSchemaVersion %d", version, db.CurrentSchemaVersion)
		}
	}

	sourceMigrations := parseMigrationSourceEntries(t, root)
	if len(sourceMigrations) != len(docMigrations) {
		t.Errorf("internal/db/db.go declares %d migrations, contract ledger documents %d", len(sourceMigrations), len(docMigrations))
	}
	for _, version := range sortedIntKeys(sourceMigrations) {
		docName, ok := docMigrations[version]
		if !ok {
			t.Errorf("internal/db/db.go declares v%d (%q) which the contract ledger does not document", version, sourceMigrations[version])
			continue
		}
		if docName != sourceMigrations[version] {
			t.Errorf("migration v%d name mismatch: contract %q, internal/db %q", version, docName, sourceMigrations[version])
		}
	}
	for _, version := range sortedIntKeys(docMigrations) {
		if _, ok := sourceMigrations[version]; !ok {
			t.Errorf("schema-ledger.md documents v%d (%q) which internal/db/db.go does not declare", version, docMigrations[version])
		}
	}

	actualTables, err := queryCoreTables(ctx, store)
	if err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	for _, name := range sortedStringKeys(actualTables) {
		if lazyTables[name] {
			t.Errorf("table %q is documented as lazily created but already exists right after db.Open", name)
			continue
		}
		if !wantTables[name] {
			t.Errorf("core.db contains table %q which the contract ledger does not document", name)
		}
	}
	for _, name := range sortedStringKeys(wantTables) {
		if !actualTables[name] {
			t.Errorf("schema-ledger.md documents table %q which does not exist in a fully migrated core.db", name)
		}
	}
	t.Logf("schema parity: version %d, %d migrations, %d tables", docVersion, len(docMigrations), len(actualTables))
}

// queryMigrationVersions returns the applied migration versions in ascending order.
func queryMigrationVersions(ctx context.Context, store *db.Store) (versions []int, retErr error) {
	rows, err := store.Reader().QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()
	for rows.Next() {
		var version int
		if serr := rows.Scan(&version); serr != nil {
			return nil, serr
		}
		versions = append(versions, version)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, rerr
	}
	return versions, nil
}

// queryCoreTables returns the set of core.db tables, excluding SQLite internal tables
// and the FTS5 shadow tables owned by SQLite.
func queryCoreTables(ctx context.Context, store *db.Store) (tables map[string]bool, retErr error) {
	rows, err := store.Reader().QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'events_fts_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()
	tables = make(map[string]bool)
	for rows.Next() {
		var name string
		if serr := rows.Scan(&name); serr != nil {
			return nil, serr
		}
		tables[name] = true
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, rerr
	}
	return tables, nil
}

// errContractStubNotInvoked is returned by the parity-test controller stubs; the
// registry contract test only inspects tool registration, never tool execution.
var errContractStubNotInvoked = errors.New("contract parity stub: not invoked")

type contractFlowControllerStub struct{}

func (contractFlowControllerStub) CreateAndStart(context.Context, mcp.FlowCreateRequest) (mcp.FlowRunInfo, error) {
	return mcp.FlowRunInfo{}, errContractStubNotInvoked
}

func (contractFlowControllerStub) AddNodes(context.Context, mcp.FlowAddNodesRequest) (mcp.FlowRunInfo, error) {
	return mcp.FlowRunInfo{}, errContractStubNotInvoked
}

func (contractFlowControllerStub) ListRuns(context.Context, bool, string) ([]mcp.FlowRunSummary, error) {
	return nil, errContractStubNotInvoked
}

func (contractFlowControllerStub) GetRun(context.Context, string) (mcp.FlowRunInfo, error) {
	return mcp.FlowRunInfo{}, errContractStubNotInvoked
}

func (contractFlowControllerStub) WaitRun(context.Context, string, time.Duration, bool) (mcp.FlowRunInfo, error) {
	return mcp.FlowRunInfo{}, errContractStubNotInvoked
}

func (contractFlowControllerStub) NodeAction(context.Context, mcp.FlowNodeActionRequest) (mcp.FlowNodeActionResult, error) {
	return mcp.FlowNodeActionResult{}, errContractStubNotInvoked
}

func (contractFlowControllerStub) CancelRun(context.Context, string) error {
	return errContractStubNotInvoked
}

func (contractFlowControllerStub) ActiveRunForSession(context.Context, string) (string, error) {
	return "", errContractStubNotInvoked
}

type contractSwarmControllerStub struct{}

func (contractSwarmControllerStub) StartRun(context.Context, mcp.SwarmStartRequest) (mcp.SwarmRunInfo, error) {
	return mcp.SwarmRunInfo{}, errContractStubNotInvoked
}

func (contractSwarmControllerStub) WaitRun(context.Context, string, time.Duration) (mcp.SwarmRunInfo, error) {
	return mcp.SwarmRunInfo{}, errContractStubNotInvoked
}

func (contractSwarmControllerStub) GetRun(context.Context, string, bool, int64, int) (mcp.SwarmRunInfo, error) {
	return mcp.SwarmRunInfo{}, errContractStubNotInvoked
}

func (contractSwarmControllerStub) ListRuns(context.Context, bool, string, int) ([]mcp.SwarmRunSummary, error) {
	return nil, errContractStubNotInvoked
}

func (contractSwarmControllerStub) ControlRun(context.Context, mcp.SwarmControlRequest) (mcp.SwarmRunInfo, error) {
	return mcp.SwarmRunInfo{}, errContractStubNotInvoked
}

func (contractSwarmControllerStub) PostEntry(context.Context, string, mcp.SwarmEntryInput) (mcp.SwarmBoardEntry, error) {
	return mcp.SwarmBoardEntry{}, errContractStubNotInvoked
}

func (contractSwarmControllerStub) ReadBoard(context.Context, string, int64, int) ([]mcp.SwarmBoardEntry, int64, error) {
	return nil, 0, errContractStubNotInvoked
}

type contractWorkspaceAdminStub struct{}

func (contractWorkspaceAdminStub) GetSettings(context.Context) (any, error) {
	return nil, errContractStubNotInvoked
}

func (contractWorkspaceAdminStub) UpdateSettings(context.Context, mcp.SettingsPatchRequest) (any, error) {
	return nil, errContractStubNotInvoked
}

func (contractWorkspaceAdminStub) ListProjects(context.Context) (any, error) {
	return nil, errContractStubNotInvoked
}

func (contractWorkspaceAdminStub) UpsertProject(context.Context, mcp.ProjectUpsertRequest) (any, error) {
	return nil, errContractStubNotInvoked
}

func (contractWorkspaceAdminStub) DeleteProject(context.Context, string) (any, error) {
	return nil, errContractStubNotInvoked
}

func (contractWorkspaceAdminStub) GetProjectConfig(context.Context, string) (any, error) {
	return nil, errContractStubNotInvoked
}

func (contractWorkspaceAdminStub) SetProjectConfig(context.Context, mcp.ProjectConfigSetRequest) (any, error) {
	return nil, errContractStubNotInvoked
}

func (contractWorkspaceAdminStub) SetSessionProjects(context.Context, mcp.SessionProjectsSetRequest) (any, error) {
	return nil, errContractStubNotInvoked
}

type contractParentContextStub struct{}

func (contractParentContextStub) InspectParentContext(context.Context, mcp.ParentContextRequest) (any, error) {
	return nil, errContractStubNotInvoked
}

type contractPeerMailboxStub struct{}

func (contractPeerMailboxStub) SendPeerMessage(context.Context, string, string, string, string, string, string, int) (db.PeerMailboxMessage, error) {
	return db.PeerMailboxMessage{}, errContractStubNotInvoked
}

func (contractPeerMailboxStub) ReadPeerMailbox(context.Context, string, string, string, string, int) ([]db.PeerMailboxMessage, error) {
	return nil, errContractStubNotInvoked
}

// contractContractFiles lists docs/contracts/*.md as sorted repo-relative paths.
func contractContractFiles(t *testing.T, root string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(root, "docs", "contracts", "*.md"))
	if err != nil {
		t.Fatalf("glob docs/contracts/*.md: %v", err)
	}
	if len(matches) == 0 {
		t.Fatal("no docs/contracts/*.md files found")
	}
	out := make([]string, 0, len(matches))
	for _, match := range matches {
		rel, rerr := filepath.Rel(root, match)
		if rerr != nil {
			t.Fatalf("relative path for %s: %v", match, rerr)
		}
		out = append(out, filepath.ToSlash(rel))
	}
	sort.Strings(out)
	return out
}

// contractDocSet lists every document that participates in the registry and Part I
// hygiene checks.
func contractDocSet(t *testing.T, root string) []string {
	t.Helper()
	required := []string{"AGENTS.md", "README.md", "docs/spec.md", "docs/design.md", "docs/test-plan.md"}
	files := make([]string, 0, len(required)+4)
	for _, rel := range required {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("required document %s: %v", rel, err)
		}
		files = append(files, rel)
	}
	files = append(files, contractContractFiles(t, root)...)
	sort.Strings(files)
	return files
}

// staleToolNameFindings reports legacy tool names found outside the normative
// prohibition section that lists them as forbidden.
func staleToolNameFindings(rel, doc string) []string {
	var findings []string
	skipping := false
	for i, line := range strings.Split(doc, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			skipping = strings.Contains(trimmed, "Names That Must Never Appear")
			continue
		}
		if skipping {
			continue
		}
		for _, needle := range contractStaleToolNames {
			if strings.Contains(line, needle) {
				findings = append(findings, fmt.Sprintf("%s:%d contains stale tool name %q", rel, i+1, needle))
			}
		}
	}
	return findings
}

// hostnameFindings reports deployment-specific hostnames in Part I documentation.
func hostnameFindings(rel, doc string) []string {
	var findings []string
	for i, line := range strings.Split(doc, "\n") {
		lowered := strings.ToLower(line)
		for _, host := range contractPartIHostnames {
			if strings.Contains(lowered, host) {
				findings = append(findings, fmt.Sprintf("%s:%d leaks deployment host %q", rel, i+1, host))
			}
		}
	}
	return findings
}

// TestMCPRegistryContractParity asserts that the MCP tool table in
// docs/contracts/api-and-mcp.md matches the tools registered on a real mcp.Server
// with every tool group attached, and enforces the documentation hygiene rules.
func TestMCPRegistryContractParity(t *testing.T) {
	root := contractRepoRoot(t)
	doc := readContractDoc(t, root, "docs/contracts/api-and-mcp.md")

	rows := markdownTableRows(doc, "Part B")
	if len(rows) == 0 {
		t.Fatal("api-and-mcp.md: Part B MCP tool table rows not found")
	}
	docTools := make(map[string]bool, len(rows))
	for _, cells := range rows {
		if len(cells) < 8 {
			t.Fatalf("api-and-mcp.md: tool row has %d cells, want 8: %v", len(cells), cells)
		}
		name := strings.Trim(strings.TrimSpace(cells[0]), "`")
		if name == "" {
			t.Fatalf("api-and-mcp.md: empty tool name in row %v", cells)
		}
		if docTools[name] {
			t.Fatalf("api-and-mcp.md: tool %q listed twice", name)
		}
		docTools[name] = true
	}

	countRe := regexp.MustCompile(`Exactly \*\*(\d+)\*\* MCP tools are registered`)
	countMatch := countRe.FindStringSubmatch(doc)
	if countMatch == nil {
		t.Fatal("api-and-mcp.md: declared MCP tool count line not found")
	}
	declaredCount, err := strconv.Atoi(countMatch[1])
	if err != nil {
		t.Fatalf("api-and-mcp.md: parse declared tool count %q: %v", countMatch[1], err)
	}
	if declaredCount != len(docTools) {
		t.Errorf("api-and-mcp.md: declared %d MCP tools but the table lists %d", declaredCount, len(docTools))
	}

	ctx := context.Background()
	dir := t.TempDir()
	blobStore, err := blobs.NewStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	store, err := db.Open(ctx, filepath.Join(dir, "core.db"), blobStore)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := store.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	srv := mcp.NewServer(store, blobStore, policy.NewBroker(&config.DaemonConfig{}))
	if ferr := srv.SetFlowController(contractFlowControllerStub{}); ferr != nil {
		t.Fatalf("SetFlowController: %v", ferr)
	}
	if serr := srv.SetSwarmController(contractSwarmControllerStub{}); serr != nil {
		t.Fatalf("SetSwarmController: %v", serr)
	}
	if aerr := srv.SetWorkspaceAdminController(contractWorkspaceAdminStub{}); aerr != nil {
		t.Fatalf("SetWorkspaceAdminController: %v", aerr)
	}
	if perr := srv.SetParentContextProvider(contractParentContextStub{}); perr != nil {
		t.Fatalf("SetParentContextProvider: %v", perr)
	}
	if merr := srv.SetPeerMailboxProvider(contractPeerMailboxStub{}); merr != nil {
		t.Fatalf("SetPeerMailboxProvider: %v", merr)
	}
	if extra := srv.ExtraToolErrors(); len(extra) > 0 {
		t.Errorf("mcp server reported %d tool registration errors: %v", len(extra), extra)
	}

	stdProf := config.ModelBehaviorProfile{
		ProfileID:    "contract-standard",
		EditStrategy: config.EditStrategyConfig{Mode: edit.ModeFuzzy4Stage},
		ToolPreset:   config.ToolPresetConfig{Preset: "standard", ToolOutputMaxLines: 200},
	}
	contexts := []struct {
		name string
		vctx mcp.ToolVisibilityContext
	}{
		{name: "standard", vctx: mcp.ToolVisibilityContext{Profile: stdProf, Interactive: true}},
		{name: "flow_worker", vctx: mcp.ToolVisibilityContext{Profile: stdProf, IsFlowWorker: true}},
		{name: "swarm_worker_shared_board", vctx: mcp.ToolVisibilityContext{Profile: stdProf, IsSwarmWorker: true, SwarmIsolationMode: "shared_board"}},
		{name: "side_session", vctx: mcp.ToolVisibilityContext{Profile: stdProf, IsSideSession: true, ParentSessionID: "contract-parent"}},
	}
	registered := make(map[string]bool, len(docTools))
	for _, c := range contexts {
		defs := srv.ListToolsForContext(c.vctx)
		if len(defs) == 0 {
			t.Errorf("context %s exposed no tools", c.name)
		}
		for _, def := range defs {
			registered[def.Name] = true
		}
	}

	for _, name := range sortedStringKeys(registered) {
		if !docTools[name] {
			t.Errorf("registered MCP tool %q is not documented in docs/contracts/api-and-mcp.md", name)
		}
	}
	for _, name := range sortedStringKeys(docTools) {
		if !registered[name] {
			t.Errorf("api-and-mcp.md documents MCP tool %q which no visibility context exposes", name)
		}
	}
	for _, name := range sortedStringKeys(registered) {
		for _, stale := range contractStaleToolNames {
			if strings.HasPrefix(name, stale) {
				t.Errorf("registered MCP tool %q matches forbidden stale name %q", name, stale)
			}
		}
	}

	// ace_web_search / ace_web_fetch are registered in DefaultRegistry but only exposed while
	// web_search.endpoint is configured (mcp.Server.ListToolsForContext derives that flag from
	// its own web_search config, so the visibility contexts above stay unconfigured here). Pin
	// the exact delta a web-enabled visibility context adds, computed from the registry itself
	// so this stays valid no matter how the parity server above is configured: consumers of
	// api-and-mcp.md must treat exactly these two tools as conditional.
	registryUnion := func(webEnabled bool) map[string]bool {
		names := make(map[string]bool)
		for _, def := range mcp.DefaultRegistry().ListToolsForContext(mcp.ToolVisibilityContext{
			Profile:          stdProf,
			Interactive:      true,
			WebSearchEnabled: webEnabled,
		}) {
			names[def.Name] = true
		}
		return names
	}
	webDisabled := registryUnion(false)
	webEnabled := registryUnion(true)
	var conditionalWebTools []string
	for _, name := range sortedStringKeys(webEnabled) {
		if !webDisabled[name] {
			conditionalWebTools = append(conditionalWebTools, name)
		}
	}
	if strings.Join(conditionalWebTools, ",") != "ace_web_fetch,ace_web_search" {
		t.Errorf("web-enabled visibility context adds %v, want exactly [ace_web_fetch ace_web_search]", conditionalWebTools)
	}
	for _, want := range []string{"ace_web_search", "ace_web_fetch"} {
		if webDisabled[want] {
			t.Errorf("conditional web tool %q must not be exposed while WebSearchEnabled is false", want)
		}
	}

	agentsDoc := readContractDoc(t, root, "AGENTS.md")
	agentsLines := len(strings.Split(strings.TrimRight(agentsDoc, "\n"), "\n"))
	if agentsLines > contractAgentsMaxLines {
		t.Errorf("AGENTS.md has %d lines, ceiling is %d", agentsLines, contractAgentsMaxLines)
	}

	retiredMock := "docs/mock/ace-lab-v7.html"
	if _, serr := os.Stat(filepath.Join(root, filepath.FromSlash(retiredMock))); serr == nil {
		t.Errorf("%s must not exist: docs/mock/ace-lab-v8.html is the only design reference", retiredMock)
	} else if !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("stat %s: %v", retiredMock, serr)
	}

	for _, rel := range contractDocSet(t, root) {
		fileDoc := readContractDoc(t, root, rel)
		if idx := strings.Index(fileDoc, "ace-lab-v7.html"); idx >= 0 {
			t.Errorf("%s:%d still references the retired ace-lab-v7.html mock", rel, strings.Count(fileDoc[:idx], "\n")+1)
		}
		for _, finding := range staleToolNameFindings(rel, fileDoc) {
			t.Error(finding)
		}
	}

	partI := append([]string{"AGENTS.md"}, contractContractFiles(t, root)...)
	for _, rel := range partI {
		for _, finding := range hostnameFindings(rel, readContractDoc(t, root, rel)) {
			t.Error(finding)
		}
	}
	t.Logf("mcp parity: %d registered tools, AGENTS.md %d lines", len(registered), agentsLines)
}
