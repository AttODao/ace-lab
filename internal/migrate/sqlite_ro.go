package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

func sqliteFileURI(absPath, query string) string {
	esc := strings.ReplaceAll(absPath, "%", "%25")
	esc = strings.ReplaceAll(esc, "?", "%3f")
	esc = strings.ReplaceAll(esc, "#", "%23")
	return "file:" + esc + "?" + query
}

func verifySQLitePragmas(ctx context.Context, pool *sql.DB, label string, wantQueryOnly, wantFK bool) error {
	if wantFK {
		var fk int
		if err := pool.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fk); err != nil {
			return fmt.Errorf("migrate: verify foreign_keys %s: %w", label, err)
		}
		if fk != 1 {
			return fmt.Errorf("migrate: source %s foreign_keys = %d, want 1", label, fk)
		}
	}
	if wantQueryOnly {
		var qo int
		if err := pool.QueryRowContext(ctx, "PRAGMA query_only;").Scan(&qo); err != nil {
			return fmt.Errorf("migrate: verify query_only %s: %w", label, err)
		}
		if qo != 1 {
			return fmt.Errorf("migrate: source %s query_only = %d, want 1", label, qo)
		}
	}
	return nil
}

func isCorruptSQLiteError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "corrupt") ||
		strings.Contains(lower, "malformed") ||
		strings.Contains(lower, "database disk image")
}

func copyFileReadOnly(srcPath, dstPath string) (retErr error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("migrate: open %s: %w", srcPath, err)
	}
	defer func() {
		if cerr := in.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("migrate: close %s: %w", srcPath, cerr))
		}
	}()
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("migrate: create staged copy %s: %w", dstPath, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		cerr := out.Close()
		return errors.Join(fmt.Errorf("migrate: copy %s -> %s: %w", srcPath, dstPath, err), cerr)
	}
	if err := out.Sync(); err != nil {
		cerr := out.Close()
		return errors.Join(fmt.Errorf("migrate: sync staged copy %s: %w", dstPath, err), cerr)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("migrate: close staged copy %s: %w", dstPath, err)
	}
	return nil
}

func nonEmptyFileExists(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return !info.IsDir() && info.Size() > 0, nil
}

func openReadOnlySQLite(ctx context.Context, srcPath string) (*sql.DB, func() error, error) {
	absPath, err := filepath.Abs(srcPath)
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: abs %s: %w", srcPath, err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: stat source DB %s: %w", absPath, err)
	}
	if info.IsDir() {
		return nil, nil, fmt.Errorf("migrate: source DB %s is a directory", absPath)
	}
	realPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: resolve symlinks %s: %w", absPath, err)
	}

	hasWAL, err := nonEmptyFileExists(realPath + "-wal")
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: stat wal %s-wal: %w", realPath, err)
	}
	hasJournal, err := nonEmptyFileExists(realPath + "-journal")
	if err != nil {
		return nil, nil, fmt.Errorf("migrate: stat journal %s-journal: %w", realPath, err)
	}

	if hasWAL || hasJournal {
		return openStagedWALReadOnlySQLite(ctx, absPath, realPath, hasWAL, hasJournal)
	}

	// No non-empty companion -wal or -journal: open directly with immutable=1 so SQLite
	// never creates -shm or -wal in the source directory (whether 0555 or 0755).
	immDSN := sqliteFileURI(realPath, "mode=ro&immutable=1&_pragma=foreign_keys(1)&_pragma=query_only(1)")
	pool, oerr := sql.Open(DriverName, immDSN)
	if oerr != nil {
		return nil, nil, fmt.Errorf("migrate: open read-only %s: %w", absPath, oerr)
	}
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	if verr := verifySQLitePragmas(ctx, pool, absPath, true, true); verr != nil {
		cerr := pool.Close()
		return nil, nil, errors.Join(verr, cerr)
	}
	var name sql.NullString
	if serr := pool.QueryRowContext(ctx, "SELECT name FROM sqlite_master LIMIT 1;").Scan(&name); serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		cerr := pool.Close()
		return nil, nil, errors.Join(fmt.Errorf("migrate: probe source %s: %w", absPath, serr), cerr)
	}
	return pool, pool.Close, nil
}

func openStagedWALReadOnlySQLite(ctx context.Context, absPath, realPath string, hasWAL, hasJournal bool) (*sql.DB, func() error, error) {
	stagingDir, merr := os.MkdirTemp("", "ace-migrate-src-*")
	if merr != nil {
		return nil, nil, fmt.Errorf("migrate: create staging dir: %w", merr)
	}
	if cerr := os.Chmod(stagingDir, 0o700); cerr != nil {
		rerr := os.RemoveAll(stagingDir)
		return nil, nil, errors.Join(fmt.Errorf("migrate: chmod staging dir: %w", cerr), rerr)
	}
	stagedDB := filepath.Join(stagingDir, "source.db")
	if cerr := copyFileReadOnly(realPath, stagedDB); cerr != nil {
		rerr := os.RemoveAll(stagingDir)
		return nil, nil, errors.Join(cerr, rerr)
	}
	if hasWAL {
		if cerr := copyFileReadOnly(realPath+"-wal", stagedDB+"-wal"); cerr != nil {
			rerr := os.RemoveAll(stagingDir)
			return nil, nil, errors.Join(cerr, rerr)
		}
	}
	if hasJournal {
		if cerr := copyFileReadOnly(realPath+"-journal", stagedDB+"-journal"); cerr != nil {
			rerr := os.RemoveAll(stagingDir)
			return nil, nil, errors.Join(cerr, rerr)
		}
	}
	// Open staged copy with write access first so SQLite replays/recovers uncheckpointed
	// WAL or rollback-journal frames, then lock the single connection to query_only = 1.
	dsn := sqliteFileURI(stagedDB, "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	pool, oerr := sql.Open(DriverName, dsn)
	if oerr != nil {
		rerr := os.RemoveAll(stagingDir)
		return nil, nil, errors.Join(fmt.Errorf("migrate: open staged DB %s: %w", stagedDB, oerr), rerr)
	}
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	var name sql.NullString
	if serr := pool.QueryRowContext(ctx, "SELECT name FROM sqlite_master LIMIT 1;").Scan(&name); serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		cerr := pool.Close()
		rerr := os.RemoveAll(stagingDir)
		return nil, nil, errors.Join(fmt.Errorf("migrate: recover staged DB %s: %w", absPath, serr), cerr, rerr)
	}
	if _, perr := pool.ExecContext(ctx, "PRAGMA query_only = 1;"); perr != nil {
		cerr := pool.Close()
		rerr := os.RemoveAll(stagingDir)
		return nil, nil, errors.Join(fmt.Errorf("migrate: set query_only on staged DB %s: %w", absPath, perr), cerr, rerr)
	}
	if verr := verifySQLitePragmas(ctx, pool, absPath, true, true); verr != nil {
		cerr := pool.Close()
		rerr := os.RemoveAll(stagingDir)
		return nil, nil, errors.Join(verr, cerr, rerr)
	}
	closer := func() error {
		cerr := pool.Close()
		rerr := os.RemoveAll(stagingDir)
		return errors.Join(cerr, rerr)
	}
	return pool, closer, nil
}

func tableExists(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var found string
	err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?;`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("migrate: check table %s: %w", name, err)
	}
	return true, nil
}

func tableColumns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	// Only fixed, trusted table names are passed to PRAGMA table_info.
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+");")
	if err != nil {
		return nil, fmt.Errorf("migrate: table_info %s: %w", table, err)
	}
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if serr := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("migrate: scan table_info %s: %w", table, serr), cerr)
		}
		cols[name] = true
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("migrate: iterate table_info %s: %w", table, rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("migrate: close table_info %s: %w", table, cerr)
	}
	return cols, nil
}

func colExpr(cols map[string]bool, name, fallback string) string {
	if cols[name] {
		return name
	}
	return fallback
}

func sanitizeNullFloat(nf sql.NullFloat64) sql.NullFloat64 {
	if !nf.Valid || math.IsNaN(nf.Float64) || math.IsInf(nf.Float64, 0) {
		return sql.NullFloat64{}
	}
	return nf
}

func sanitizeRequiredFloat(nf sql.NullFloat64) float64 {
	if !nf.Valid || math.IsNaN(nf.Float64) || math.IsInf(nf.Float64, 0) {
		return 0.0
	}
	return nf.Float64
}

func readTableAsMaps(ctx context.Context, db *sql.DB, table string) ([]map[string]any, error) {
	// Only fixed, trusted table names are passed here.
	rows, err := db.QueryContext(ctx, "SELECT * FROM "+table+";")
	if err != nil {
		return nil, fmt.Errorf("migrate: query %s: %w", table, err)
	}
	cols, err := rows.Columns()
	if err != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("migrate: columns %s: %w", table, err), cerr)
	}
	var out []map[string]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if serr := rows.Scan(ptrs...); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("migrate: scan %s: %w", table, serr), cerr)
		}
		rec := make(map[string]any, len(cols))
		for i, c := range cols {
			switch v := vals[i].(type) {
			case []byte:
				if utf8.Valid(v) {
					rec[c] = string(v)
				} else {
					rec[c] = append([]byte(nil), v...)
				}
			case float64:
				if math.IsNaN(v) || math.IsInf(v, 0) {
					rec[c] = nil
				} else {
					rec[c] = v
				}
			case float32:
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
					rec[c] = nil
				} else {
					rec[c] = v
				}
			default:
				rec[c] = v
			}
		}
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("migrate: iterate %s: %w", table, rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("migrate: close %s rows: %w", table, cerr)
	}
	return out, nil
}

func marshalRelated(items []map[string]any) (string, error) {
	if len(items) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "", fmt.Errorf("migrate: marshal related rows: %w", err)
	}
	return string(b), nil
}

func anyToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

func anyToNullString(v any) sql.NullString {
	if v == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: anyToString(v), Valid: true}
}

func anyToNullFloat(v any) sql.NullFloat64 {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return sql.NullFloat64{}
		}
		return sql.NullFloat64{Float64: x, Valid: true}
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return sql.NullFloat64{}
		}
		return sql.NullFloat64{Float64: f, Valid: true}
	case int64:
		return sql.NullFloat64{Float64: float64(x), Valid: true}
	case int:
		return sql.NullFloat64{Float64: float64(x), Valid: true}
	default:
		return sql.NullFloat64{}
	}
}

func anyToNullInt(v any) sql.NullInt64 {
	switch x := v.(type) {
	case int64:
		return sql.NullInt64{Int64: x, Valid: true}
	case int:
		return sql.NullInt64{Int64: int64(x), Valid: true}
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return sql.NullInt64{}
		}
		return sql.NullInt64{Int64: int64(x), Valid: true}
	default:
		return sql.NullInt64{}
	}
}
