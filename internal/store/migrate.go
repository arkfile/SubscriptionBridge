package store

import (
	"context"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"

	"github.com/arkfile/SubscriptionBridge/internal/protocol"
	"github.com/arkfile/SubscriptionBridge/migrations"
	"github.com/rqlite/gorqlite"
)

// ApplyMigrations applies pending SQL migrations in one rqlite write request per file.
func ApplyMigrations(ctx context.Context, db *RQLite) error {
	files, err := listMigrations()
	if err != nil {
		return err
	}
	if err := db.write(ctx, []gorqlite.ParameterizedStatement{{
		Query: `CREATE TABLE IF NOT EXISTS sb_schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at TEXT NOT NULL
		) STRICT`,
	}}); err != nil {
		return err
	}
	for _, f := range files {
		n, err := migrationApplied(ctx, db, f.version)
		if err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		stmts, err := splitSQL(f.sql)
		if err != nil {
			return fmt.Errorf("migration %d: %w", f.version, err)
		}
		now := protocol.FormatUTC(db.Now())
		params := make([]gorqlite.ParameterizedStatement, 0, len(stmts)+1)
		for _, stmt := range stmts {
			params = append(params, gorqlite.ParameterizedStatement{Query: stmt})
		}
		params = append(params, gorqlite.ParameterizedStatement{
			Query:     `INSERT INTO sb_schema_migrations(version, applied_at) VALUES (?, ?)`,
			Arguments: []any{f.version, now},
		})
		if err := db.write(ctx, params); err != nil {
			applied, checkErr := migrationApplied(ctx, db, f.version)
			if checkErr == nil && applied > 0 {
				continue
			}
			return fmt.Errorf("migration %d: %w", f.version, err)
		}
	}
	return nil
}

// migrationApplied reports whether version is already recorded.
func migrationApplied(ctx context.Context, db *RQLite, version int) (int, error) {
	qr, err := db.query(ctx, `SELECT COUNT(*) FROM sb_schema_migrations WHERE version=?`, version)
	if err != nil {
		return 0, err
	}
	if !qr.Next() {
		return 0, nil
	}
	vals, err := qr.Slice()
	if err != nil {
		return 0, err
	}
	n, err := scanInt64(vals[0])
	return int(n), err
}

// CheckSchema requires the applied schema version to match CurrentSchemaVersion.
func CheckSchema(ctx context.Context, db *RQLite) error {
	v, err := db.SchemaVersion(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSchemaMismatch, err)
	}
	if v != CurrentSchemaVersion {
		return fmt.Errorf("%w: have %d want %d", ErrSchemaMismatch, v, CurrentSchemaVersion)
	}
	ok, err := db.ForeignKeysEnabled(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("rqlite foreign keys are disabled")
	}
	return nil
}

type migFile struct {
	version int
	sql     string
}

// listMigrations loads numbered migration files from the embedded FS.
func listMigrations() ([]migFile, error) {
	var files []migFile
	err := fs.WalkDir(migrations.FS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".sql") {
			return err
		}
		raw, err := fs.ReadFile(migrations.FS, path)
		if err != nil {
			return err
		}
		base := d.Name()
		num := strings.SplitN(base, "_", 2)[0]
		ver, err := strconv.Atoi(num)
		if err != nil {
			ver = 1
		}
		files = append(files, migFile{version: ver, sql: string(raw)})
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].version < files[j].version })
	return files, err
}

// splitSQL splits a migration file into individual statements.
func splitSQL(sqlText string) ([]string, error) {
	var out []string
	var b strings.Builder
	for _, line := range strings.Split(sqlText, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "--") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
		if strings.HasSuffix(trim, ";") {
			stmt := strings.TrimSpace(b.String())
			stmt = strings.TrimSuffix(stmt, ";")
			if stmt != "" {
				out = append(out, stmt)
			}
			b.Reset()
		}
	}
	if strings.TrimSpace(b.String()) != "" {
		return nil, fmt.Errorf("unterminated SQL statement")
	}
	return out, nil
}
