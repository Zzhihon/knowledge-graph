package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite" // Pure-Go SQLite driver (WAL + FTS5, CGO_ENABLED=0).
)

const sqliteDriverName = "sqlite"

// SQLiteRowQuerier matches *sql.DB, *sql.Conn, and *sql.Tx for read helpers.
type SQLiteRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// OpenRW opens (creating parent directories and the file if needed) a SQLite
// database in read-write WAL mode with busy_timeout=5000 and foreign_keys=ON.
// Passing ":memory:" opens an isolated in-memory database pinned to 1 connection.
func OpenRW(ctx context.Context, path string) (*sql.DB, error) {
	if path == "" {
		return nil, errors.New("sqlite path must not be empty")
	}
	var dsn string
	if path == ":memory:" {
		dsn = ":memory:?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"
	} else {
		absPath, err := filepath.Abs(ExpandUser(path))
		if err != nil {
			return nil, fmt.Errorf("resolve sqlite path %q: %w", path, err)
		}
		if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
			return nil, fmt.Errorf("create sqlite parent dir for %q: %w", absPath, err)
		}
		dsn = fileURI(absPath,
			"_pragma=journal_mode(WAL)",
			"_pragma=busy_timeout(5000)",
			"_pragma=foreign_keys(ON)",
			"_pragma=synchronous(NORMAL)",
		)
	}

	db, err := sql.Open(sqliteDriverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite rw %q: %w", path, err)
	}
	// Serialize in-process writes through one pooled connection so WAL writers
	// never contend on SQLITE_BUSY within the same process and ":memory:" stays
	// attached to a single database instance.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite rw %q: %w", path, err)
	}
	return db, nil
}

// OpenRO opens an existing SQLite database in strict engine-level read-only mode
// (mode=ro&immutable=0 + PRAGMA query_only=ON + busy_timeout=5000).
// It NEVER creates missing directories or files (returns wrapped os.ErrNotExist)
// and NEVER mutates journal_mode or runs migrations.
func OpenRO(ctx context.Context, path string) (*sql.DB, error) {
	if path == "" {
		return nil, errors.New("sqlite path must not be empty")
	}
	var (
		dsn      string
		maxConns = 4
	)
	if path == ":memory:" {
		dsn = ":memory:?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=query_only(ON)"
		maxConns = 1
	} else {
		absPath, err := filepath.Abs(ExpandUser(path))
		if err != nil {
			return nil, fmt.Errorf("resolve sqlite path %q: %w", path, err)
		}
		info, err := os.Stat(absPath)
		if err != nil {
			return nil, fmt.Errorf("sqlite database not found %q: %w", absPath, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("sqlite path %q is a directory", absPath)
		}
		dsn = fileURI(absPath,
			"mode=ro",
			"immutable=0",
			"_pragma=query_only(ON)",
			"_pragma=busy_timeout(5000)",
		)
	}

	db, err := sql.Open(sqliteDriverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite ro %q: %w", path, err)
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite ro %q: %w", path, err)
	}
	return db, nil
}

// fileURI builds a properly percent-encoded SQLite file: URI preserving query order.
func fileURI(absPath string, rawParams ...string) string {
	u := url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(absPath),
	}
	base := u.String()
	if len(rawParams) == 0 {
		return base
	}
	sep := "?"
	for _, p := range rawParams {
		base += sep + p
		sep = "&"
	}
	return base
}

// UserVersion reads PRAGMA user_version from the database.
func UserVersion(ctx context.Context, q SQLiteRowQuerier) (int, error) {
	var v int
	if err := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return 0, fmt.Errorf("read PRAGMA user_version: %w", err)
	}
	return v, nil
}

// TableExists reports whether a table or virtual table with the given name exists.
func TableExists(ctx context.Context, q SQLiteRowQuerier, name string) (bool, error) {
	var exists int
	err := q.QueryRowContext(
		ctx,
		"SELECT 1 FROM sqlite_master WHERE type IN ('table', 'view') AND name = ? LIMIT 1",
		name,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check sqlite table %q: %w", name, err)
	}
	return true, nil
}

// TableColumns returns the set of column names present on an existing table.
func TableColumns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%q)", table))
	if err != nil {
		return nil, fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	defer rows.Close()

	cols := make(map[string]bool)
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return nil, fmt.Errorf("scan table_info(%s): %w", table, err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate table_info(%s): %w", table, err)
	}
	return cols, nil
}

// WithImmediateTx acquires a dedicated SQLite connection and runs fn inside a
// BEGIN IMMEDIATE transaction, guaranteeing write-lock acquisition up front and
// safe rollback on error or panic.
func WithImmediateTx(ctx context.Context, db *sql.DB, fn func(ctx context.Context, conn *sql.Conn) error) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire sqlite conn: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if err := fn(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit immediate tx: %w", err)
	}
	committed = true
	return nil
}

// IsQueryOnly reports whether PRAGMA query_only is enabled on the database.
func IsQueryOnly(ctx context.Context, q SQLiteRowQuerier) (bool, error) {
	var v int
	if err := q.QueryRowContext(ctx, "PRAGMA query_only").Scan(&v); err != nil {
		return false, fmt.Errorf("read PRAGMA query_only: %w", err)
	}
	return v != 0, nil
}
