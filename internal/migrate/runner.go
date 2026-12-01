package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
)

var identifierRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type Runner struct {
	DB               *sql.DB
	Directory        string
	DownDir          string
	HistoryTable     string
	historySQL       string
	historySchemaSQL string
}

type Applied struct {
	Version     string
	Name        string
	Checksum    string
	AppliedAt   time.Time
	ExecutionMS int64
	Baseline    bool
}

func Open(ctx context.Context, url, directory, downDir, historyTable string) (*Runner, error) {
	if url == "" {
		return nil, errors.New("database url is empty")
	}
	parts := strings.Split(historyTable, ".")
	if len(parts) < 1 || len(parts) > 2 {
		return nil, fmt.Errorf("invalid history_table %q", historyTable)
	}
	for _, part := range parts {
		if !identifierRE.MatchString(part) {
			return nil, fmt.Errorf("invalid history_table %q", historyTable)
		}
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	r := &Runner{DB: db, Directory: directory, DownDir: downDir, HistoryTable: historyTable, historySQL: pgx.Identifier(parts).Sanitize()}
	if len(parts) == 2 {
		r.historySchemaSQL = pgx.Identifier{parts[0]}.Sanitize()
	}
	return r, nil
}

func (r *Runner) Close() error { return r.DB.Close() }

func (r *Runner) ensureHistory(ctx context.Context) error {
	if r.historySchemaSQL != "" {
		if _, err := r.DB.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+r.historySchemaSQL); err != nil {
			return fmt.Errorf("create migration history schema: %w", err)
		}
	}
	q := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
version text PRIMARY KEY,
name text NOT NULL,
checksum char(64) NOT NULL,
applied_at timestamptz NOT NULL DEFAULT now(),
execution_time_ms bigint NOT NULL DEFAULT 0,
baseline boolean NOT NULL DEFAULT false
)`, r.historySQL)
	_, err := r.DB.ExecContext(ctx, q)
	if err != nil {
		return fmt.Errorf("create migration history: %w", err)
	}
	return nil
}

func (r *Runner) Applied(ctx context.Context) ([]Applied, error) {
	if err := r.ensureHistory(ctx); err != nil {
		return nil, err
	}
	q := fmt.Sprintf(`SELECT version, name, checksum, applied_at, execution_time_ms, baseline FROM %s ORDER BY version`, r.historySQL)
	rows, err := r.DB.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("query migration history: %w", err)
	}
	defer rows.Close()
	var out []Applied
	for rows.Next() {
		var a Applied
		if err := rows.Scan(&a.Version, &a.Name, &a.Checksum, &a.AppliedAt, &a.ExecutionMS, &a.Baseline); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (r *Runner) Validate(ctx context.Context) error {
	files, err := LoadFiles(r.Directory)
	if err != nil {
		return err
	}
	applied, err := r.Applied(ctx)
	if err != nil {
		return err
	}
	byVersion := make(map[string]File, len(files))
	for _, file := range files {
		byVersion[file.Version] = file
	}
	for _, a := range applied {
		file, ok := byVersion[a.Version]
		if !ok {
			return fmt.Errorf("applied migration %s_%s is missing locally", a.Version, a.Name)
		}
		if file.Checksum != a.Checksum {
			return fmt.Errorf("checksum mismatch for %s_%s", a.Version, a.Name)
		}
	}
	return nil
}

func (r *Runner) Up(ctx context.Context) (int, error) {
	files, err := LoadFiles(r.Directory)
	if err != nil {
		return 0, err
	}
	applied, err := r.Applied(ctx)
	if err != nil {
		return 0, err
	}
	known := make(map[string]Applied, len(applied))
	for _, a := range applied {
		known[a.Version] = a
	}
	count := 0
	for _, file := range files {
		if a, ok := known[file.Version]; ok {
			if a.Checksum != file.Checksum {
				return count, fmt.Errorf("checksum mismatch for applied migration %s_%s", file.Version, file.Name)
			}
			continue
		}
		started := time.Now()
		if err := ExecuteSQL(ctx, r.DB, file.SQL); err != nil {
			return count, fmt.Errorf("apply %s_%s: %w", file.Version, file.Name, err)
		}
		elapsed := time.Since(started).Milliseconds()
		q := fmt.Sprintf(`INSERT INTO %s (version, name, checksum, execution_time_ms) VALUES ($1, $2, $3, $4)`, r.historySQL)
		if _, err := r.DB.ExecContext(ctx, q, file.Version, file.Name, file.Checksum, elapsed); err != nil {
			return count, fmt.Errorf("record %s_%s: %w", file.Version, file.Name, err)
		}
		count++
	}
	return count, nil
}

func (r *Runner) Down(ctx context.Context) (Applied, error) {
	applied, err := r.Applied(ctx)
	if err != nil {
		return Applied{}, err
	}
	if len(applied) == 0 {
		return Applied{}, errors.New("no applied migration to roll back")
	}
	last := applied[len(applied)-1]
	if last.Baseline {
		return Applied{}, fmt.Errorf("migration %s is a baseline and cannot be rolled back", last.Version)
	}
	path := filepath.Join(r.DownDir, last.Version+"_"+last.Name+".sql")
	body, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Applied{}, fmt.Errorf("migration %s has no down file at %s", last.Version, path)
		}
		return Applied{}, err
	}
	if err := ExecuteSQL(ctx, r.DB, string(body)); err != nil {
		return Applied{}, fmt.Errorf("roll back %s_%s: %w", last.Version, last.Name, err)
	}
	q := fmt.Sprintf(`DELETE FROM %s WHERE version = $1`, r.historySQL)
	if _, err := r.DB.ExecContext(ctx, q, last.Version); err != nil {
		return Applied{}, fmt.Errorf("remove history for %s: %w", last.Version, err)
	}
	return last, nil
}

func (r *Runner) Baseline(ctx context.Context) (int, error) {
	files, err := LoadFiles(r.Directory)
	if err != nil {
		return 0, err
	}
	if err := r.ensureHistory(ctx); err != nil {
		return 0, err
	}
	q := fmt.Sprintf(`INSERT INTO %s (version, name, checksum, baseline) VALUES ($1, $2, $3, true) ON CONFLICT (version) DO NOTHING`, r.historySQL)
	count := 0
	for _, file := range files {
		result, err := r.DB.ExecContext(ctx, q, file.Version, file.Name, file.Checksum)
		if err != nil {
			return count, err
		}
		if n, _ := result.RowsAffected(); n > 0 {
			count++
		}
	}
	return count, nil
}

func (r *Runner) BaselineTo(
	ctx context.Context,
	toVersion string,
) (int, error) {
	if toVersion == "" {
		return 0, fmt.Errorf("baseline target version is required")
	}

	files, err := LoadFiles(r.Directory)
	if err != nil {
		return 0, err
	}

	// Require an exact migration version.
	targetIndex := -1
	for i, file := range files {
		if file.Version == toVersion {
			targetIndex = i
			break
		}
	}

	if targetIndex == -1 {
		return 0, fmt.Errorf(
			"migration version %q not found",
			toVersion,
		)
	}

	// Validate previously recorded checksums.
	if err := r.Validate(ctx); err != nil {
		return 0, fmt.Errorf(
			"validate migration history: %w",
			err,
		)
	}

	// Do not baseline behind an already applied version.
	applied, err := r.Applied(ctx)
	if err != nil {
		return 0, err
	}

	for _, item := range applied {
		if item.Version > toVersion {
			return 0, fmt.Errorf(
				"migration %s is already recorded after baseline target %s",
				item.Version,
				toVersion,
			)
		}
	}

	// Register the baseline atomically.
	tx, err := r.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	query := fmt.Sprintf(`
        INSERT INTO %s
            (version, name, checksum, baseline)
        VALUES ($1, $2, $3, true)
        ON CONFLICT (version) DO NOTHING
    `, r.historySQL)

	count := 0

	for _, file := range files[:targetIndex+1] {
		result, err := tx.ExecContext(
			ctx,
			query,
			file.Version,
			file.Name,
			file.Checksum,
		)
		if err != nil {
			return 0, fmt.Errorf(
				"baseline %s: %w",
				file.Version,
				err,
			)
		}

		affected, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}

		count += int(affected)
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}

	return count, nil
}
