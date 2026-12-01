package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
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

const (
	StatusRunning  = "running"
	StatusFailed   = "failed"
	StatusApplied  = "applied"
	StatusBaseline = "baseline"
)

var identifierRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type Runner struct {
	DB               *sql.DB
	Directory        string
	DownDir          string
	HistoryTable     string
	historySQL       string
	historySchemaSQL string
	lockKey          int64
}

type Applied struct {
	Version             string
	Name                string
	Checksum            string
	AppliedAt           time.Time
	ExecutionMS         int64
	Baseline            bool
	Status              string
	Direction           string
	CompletedStatements int
	TotalStatements     int
	CurrentStatement    int
	Error               string
}

type queryExecutor interface {
	contextExecutor
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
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
	r := &Runner{
		DB:           db,
		Directory:    directory,
		DownDir:      downDir,
		HistoryTable: historyTable,
		historySQL:   pgx.Identifier(parts).Sanitize(),
		lockKey:      advisoryLockKey(historyTable),
	}
	if len(parts) == 2 {
		r.historySchemaSQL = pgx.Identifier{parts[0]}.Sanitize()
	}
	return r, nil
}

func advisoryLockKey(historyTable string) int64 {
	sum := sha256.Sum256([]byte("schemy:migration-lock:v1:" + historyTable))
	return int64(binary.BigEndian.Uint64(sum[:8]))
}

func (r *Runner) Close() error { return r.DB.Close() }

func (r *Runner) ensureHistory(ctx context.Context) error {
	return r.ensureHistoryWith(ctx, r.DB)
}

func (r *Runner) ensureHistoryWith(ctx context.Context, exec contextExecutor) error {
	if r.historySchemaSQL != "" {
		if _, err := exec.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+r.historySchemaSQL); err != nil {
			return fmt.Errorf("create migration history schema: %w", err)
		}
	}
	create := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
version text PRIMARY KEY,
name text NOT NULL,
checksum char(64) NOT NULL,
applied_at timestamptz NOT NULL DEFAULT now(),
execution_time_ms bigint NOT NULL DEFAULT 0,
baseline boolean NOT NULL DEFAULT false,
status text NOT NULL DEFAULT 'applied',
direction text NOT NULL DEFAULT 'up',
completed_statements integer NOT NULL DEFAULT 0,
total_statements integer NOT NULL DEFAULT 0,
current_statement integer NOT NULL DEFAULT 0,
error text NOT NULL DEFAULT '',
updated_at timestamptz NOT NULL DEFAULT now()
)`, r.historySQL)
	if _, err := exec.ExecContext(ctx, create); err != nil {
		return fmt.Errorf("create migration history: %w", err)
	}
	// Existing installations are upgraded in place. Each ALTER is idempotent.
	columns := []string{
		"status text NOT NULL DEFAULT 'applied'",
		"direction text NOT NULL DEFAULT 'up'",
		"completed_statements integer NOT NULL DEFAULT 0",
		"total_statements integer NOT NULL DEFAULT 0",
		"current_statement integer NOT NULL DEFAULT 0",
		"error text NOT NULL DEFAULT ''",
		"updated_at timestamptz NOT NULL DEFAULT now()",
	}
	for _, column := range columns {
		if _, err := exec.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN IF NOT EXISTS %s", r.historySQL, column)); err != nil {
			return fmt.Errorf("upgrade migration history: %w", err)
		}
	}
	if _, err := exec.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET status = 'baseline' WHERE baseline AND status = 'applied'`, r.historySQL)); err != nil {
		return fmt.Errorf("upgrade baseline migration state: %w", err)
	}
	return nil
}

func (r *Runner) Applied(ctx context.Context) ([]Applied, error) {
	if err := r.ensureHistory(ctx); err != nil {
		return nil, err
	}
	return r.records(ctx, r.DB)
}

func (r *Runner) records(ctx context.Context, exec queryExecutor) ([]Applied, error) {
	q := fmt.Sprintf(`SELECT version, name, checksum, applied_at, execution_time_ms, baseline,
status, direction, completed_statements, total_statements, current_statement, error
FROM %s ORDER BY version`, r.historySQL)
	rows, err := exec.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("query migration history: %w", err)
	}
	defer rows.Close()
	var out []Applied
	for rows.Next() {
		var item Applied
		if err := rows.Scan(
			&item.Version, &item.Name, &item.Checksum, &item.AppliedAt,
			&item.ExecutionMS, &item.Baseline, &item.Status, &item.Direction,
			&item.CompletedStatements, &item.TotalStatements,
			&item.CurrentStatement, &item.Error,
		); err != nil {
			return nil, fmt.Errorf("scan migration history: %w", err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read migration history: %w", err)
	}
	return out, nil
}

func (r *Runner) Validate(ctx context.Context) error {
	files, err := LoadFiles(r.Directory)
	if err != nil {
		return err
	}
	records, err := r.Applied(ctx)
	if err != nil {
		return err
	}
	return validateRecords(files, records)
}

func validateRecords(files []File, records []Applied) error {
	if err := validateChecksums(files, records); err != nil {
		return err
	}
	for _, record := range records {
		if record.Status != StatusApplied && record.Status != StatusBaseline {
			return fmt.Errorf(
				"migration %s_%s is %s (%d/%d statements complete): %s",
				record.Version, record.Name, record.Status,
				record.CompletedStatements, record.TotalStatements, record.Error,
			)
		}
	}
	return nil
}

func validateChecksums(files []File, records []Applied) error {
	byVersion := make(map[string]File, len(files))
	for _, file := range files {
		byVersion[file.Version] = file
	}
	for _, record := range records {
		file, ok := byVersion[record.Version]
		if !ok {
			return fmt.Errorf("recorded migration %s_%s is missing locally", record.Version, record.Name)
		}
		if file.Checksum != record.Checksum {
			return fmt.Errorf("checksum mismatch for %s_%s", record.Version, record.Name)
		}
	}
	return nil
}

func (r *Runner) withMigrationLock(ctx context.Context, operation func(*sql.Conn) error) (err error) {
	conn, err := r.DB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection for migration lock: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", r.lockKey); err != nil {
		return fmt.Errorf("acquire migration advisory lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var unlocked bool
		unlockErr := conn.QueryRowContext(unlockCtx, "SELECT pg_advisory_unlock($1)", r.lockKey).Scan(&unlocked)
		if unlockErr == nil && !unlocked {
			unlockErr = errors.New("PostgreSQL reported that the advisory lock was not held")
		}
		if unlockErr != nil {
			err = errors.Join(err, fmt.Errorf("release migration advisory lock: %w", unlockErr))
		}
	}()
	return operation(conn)
}

func (r *Runner) Up(ctx context.Context) (count int, err error) {
	err = r.withMigrationLock(ctx, func(conn *sql.Conn) error {
		files, err := LoadFiles(r.Directory)
		if err != nil {
			return err
		}
		if err := r.ensureHistoryWith(ctx, conn); err != nil {
			return err
		}
		records, err := r.records(ctx, conn)
		if err != nil {
			return err
		}
		if err := validateChecksums(files, records); err != nil {
			return err
		}
		known := make(map[string]Applied, len(records))
		for _, record := range records {
			known[record.Version] = record
		}
		for _, file := range files {
			record, exists := known[file.Version]
			if exists && record.Checksum != file.Checksum {
				return fmt.Errorf("checksum mismatch for recorded migration %s_%s", file.Version, file.Name)
			}
			if exists && (record.Status == StatusApplied || record.Status == StatusBaseline) {
				continue
			}
			if exists && record.Direction != "up" {
				return fmt.Errorf("migration %s_%s has an incomplete down operation", file.Version, file.Name)
			}
			if exists && record.Status == StatusRunning {
				return fmt.Errorf(
					"migration %s_%s has ambiguous running state at statement %d; inspect the database before retrying",
					file.Version, file.Name, record.CurrentStatement,
				)
			}

			statements := parseStatements(file.SQL)
			if hasNonTransactionalStatement(statements) {
				if err := r.applyNonTransactional(ctx, conn, file, statements, record, exists); err != nil {
					return fmt.Errorf("apply %s_%s: %w", file.Version, file.Name, err)
				}
			} else {
				if exists {
					return fmt.Errorf("migration %s_%s has unexpected partial transactional state", file.Version, file.Name)
				}
				if err := r.applyTransactional(ctx, conn, file, statements); err != nil {
					return fmt.Errorf("apply %s_%s: %w", file.Version, file.Name, err)
				}
			}
			count++
		}
		return nil
	})
	return count, err
}

func (r *Runner) applyTransactional(ctx context.Context, conn *sql.Conn, file File, statements []sqlStatement) error {
	started := time.Now()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
		resetSession(conn)
	}()
	if err := executeStatements(ctx, tx, statements, 0); err != nil {
		return err
	}
	query := fmt.Sprintf(`INSERT INTO %s
(version, name, checksum, execution_time_ms, status, direction, completed_statements, total_statements, current_statement)
VALUES ($1, $2, $3, $4, 'applied', 'up', $5, $5, 0)`, r.historySQL)
	if _, err := tx.ExecContext(ctx, query, file.Version, file.Name, file.Checksum, time.Since(started).Milliseconds(), len(statements)); err != nil {
		return fmt.Errorf("record migration history: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration and history: %w", err)
	}
	return nil
}

func (r *Runner) applyNonTransactional(
	ctx context.Context,
	conn *sql.Conn,
	file File,
	statements []sqlStatement,
	record Applied,
	exists bool,
) error {
	defer resetSession(conn)
	start := 0
	if exists {
		if record.Status != StatusFailed {
			return fmt.Errorf("cannot resume migration in state %q", record.Status)
		}
		start = record.CompletedStatements
		if start < 0 || start >= len(statements) || record.TotalStatements != len(statements) {
			return fmt.Errorf("invalid statement checkpoint %d/%d", start, record.TotalStatements)
		}
	} else {
		query := fmt.Sprintf(`INSERT INTO %s
(version, name, checksum, status, direction, completed_statements, total_statements, current_statement)
VALUES ($1, $2, $3, 'running', 'up', 0, $4, 1)`, r.historySQL)
		if _, err := conn.ExecContext(ctx, query, file.Version, file.Name, file.Checksum, len(statements)); err != nil {
			return fmt.Errorf("initialize non-transactional history: %w", err)
		}
	}

	started := time.Now()
	for i := start; i < len(statements); i++ {
		markRunning := fmt.Sprintf(`UPDATE %s SET status = 'running', current_statement = $2,
error = '', updated_at = now() WHERE version = $1`, r.historySQL)
		if _, err := conn.ExecContext(ctx, markRunning, file.Version, i+1); err != nil {
			return fmt.Errorf("mark statement %d running: %w", i+1, err)
		}
		if err := executeStatement(ctx, conn, statements[i], i); err != nil {
			markFailed := fmt.Sprintf(`UPDATE %s SET status = 'failed', error = $2,
updated_at = now() WHERE version = $1`, r.historySQL)
			if _, recordErr := conn.ExecContext(ctx, markFailed, file.Version, err.Error()); recordErr != nil {
				return errors.Join(err, fmt.Errorf("record failed statement %d: %w", i+1, recordErr))
			}
			return err
		}
		checkpoint := fmt.Sprintf(`UPDATE %s SET completed_statements = $2,
execution_time_ms = execution_time_ms + $3, updated_at = now() WHERE version = $1`, r.historySQL)
		if _, err := conn.ExecContext(ctx, checkpoint, file.Version, i+1, time.Since(started).Milliseconds()); err != nil {
			return fmt.Errorf("checkpoint completed statement %d: %w", i+1, err)
		}
		started = time.Now()
	}
	finish := fmt.Sprintf(`UPDATE %s SET status = 'applied', current_statement = 0,
error = '', applied_at = now(), updated_at = now() WHERE version = $1`, r.historySQL)
	if _, err := conn.ExecContext(ctx, finish, file.Version); err != nil {
		return fmt.Errorf("mark migration applied: %w", err)
	}
	return nil
}

func (r *Runner) Down(ctx context.Context) (result Applied, err error) {
	err = r.withMigrationLock(ctx, func(conn *sql.Conn) error {
		if err := r.ensureHistoryWith(ctx, conn); err != nil {
			return err
		}
		files, err := LoadFiles(r.Directory)
		if err != nil {
			return err
		}
		records, err := r.records(ctx, conn)
		if err != nil {
			return err
		}
		if err := validateChecksums(files, records); err != nil {
			return err
		}
		if len(records) == 0 {
			return errors.New("no applied migration to roll back")
		}
		last := records[len(records)-1]
		for _, record := range records[:len(records)-1] {
			if record.Status != StatusApplied && record.Status != StatusBaseline {
				return fmt.Errorf("migration %s_%s is %s; resolve it before down", record.Version, record.Name, record.Status)
			}
		}
		if last.Status != StatusApplied {
			if last.Status != StatusFailed || last.Direction != "down" {
				return fmt.Errorf("migration %s_%s is %s; resolve it before down", last.Version, last.Name, last.Status)
			}
		}
		if last.Baseline || last.Status == StatusBaseline {
			return fmt.Errorf("migration %s is a baseline and cannot be rolled back", last.Version)
		}
		path := filepath.Join(r.DownDir, last.Version+"_"+last.Name+".sql")
		body, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("migration %s has no down file at %s", last.Version, path)
			}
			return fmt.Errorf("read down migration: %w", err)
		}
		statements := parseStatements(string(body))
		if hasNonTransactionalStatement(statements) {
			if err := r.downNonTransactional(ctx, conn, last, statements); err != nil {
				return fmt.Errorf("roll back %s_%s: %w", last.Version, last.Name, err)
			}
		} else {
			tx, err := conn.BeginTx(ctx, nil)
			if err != nil {
				return fmt.Errorf("begin down transaction: %w", err)
			}
			defer func() {
				_ = tx.Rollback()
				resetSession(conn)
			}()
			if err := executeStatements(ctx, tx, statements, 0); err != nil {
				return fmt.Errorf("roll back %s_%s: %w", last.Version, last.Name, err)
			}
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE version = $1`, r.historySQL), last.Version); err != nil {
				return fmt.Errorf("remove history for %s: %w", last.Version, err)
			}
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("commit down migration: %w", err)
			}
		}
		result = last
		return nil
	})
	return result, err
}

func (r *Runner) downNonTransactional(ctx context.Context, conn *sql.Conn, record Applied, statements []sqlStatement) error {
	defer resetSession(conn)
	start := 0
	if record.Status == StatusFailed {
		start = record.CompletedStatements
		if record.TotalStatements != len(statements) || start < 0 || start >= len(statements) {
			return fmt.Errorf("invalid down statement checkpoint %d/%d", start, record.TotalStatements)
		}
	} else {
		initialize := fmt.Sprintf(`UPDATE %s SET status = 'running', direction = 'down',
completed_statements = 0, total_statements = $2, current_statement = 1, error = '', updated_at = now()
WHERE version = $1`, r.historySQL)
		if _, err := conn.ExecContext(ctx, initialize, record.Version, len(statements)); err != nil {
			return fmt.Errorf("initialize non-transactional down history: %w", err)
		}
	}
	for i := start; i < len(statements); i++ {
		markRunning := fmt.Sprintf(`UPDATE %s SET status = 'running', current_statement = $2,
error = '', updated_at = now() WHERE version = $1`, r.historySQL)
		if _, err := conn.ExecContext(ctx, markRunning, record.Version, i+1); err != nil {
			return fmt.Errorf("mark down statement %d running: %w", i+1, err)
		}
		if err := executeStatement(ctx, conn, statements[i], i); err != nil {
			markFailed := fmt.Sprintf(`UPDATE %s SET status = 'failed', error = $2,
updated_at = now() WHERE version = $1`, r.historySQL)
			if _, recordErr := conn.ExecContext(ctx, markFailed, record.Version, err.Error()); recordErr != nil {
				return errors.Join(err, fmt.Errorf("record failed down statement %d: %w", i+1, recordErr))
			}
			return err
		}
		checkpoint := fmt.Sprintf(`UPDATE %s SET completed_statements = $2, updated_at = now() WHERE version = $1`, r.historySQL)
		if _, err := conn.ExecContext(ctx, checkpoint, record.Version, i+1); err != nil {
			return fmt.Errorf("checkpoint completed down statement %d: %w", i+1, err)
		}
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE version = $1`, r.historySQL), record.Version); err != nil {
		return fmt.Errorf("remove history after non-transactional down: %w", err)
	}
	return nil
}

func (r *Runner) Baseline(ctx context.Context) (count int, err error) {
	err = r.withMigrationLock(ctx, func(conn *sql.Conn) error {
		files, err := LoadFiles(r.Directory)
		if err != nil {
			return err
		}
		if err := r.ensureHistoryWith(ctx, conn); err != nil {
			return err
		}
		records, err := r.records(ctx, conn)
		if err != nil {
			return err
		}
		if err := validateRecords(files, records); err != nil {
			return fmt.Errorf("validate migration history: %w", err)
		}
		return r.baselineFiles(ctx, conn, files, &count)
	})
	return count, err
}

func (r *Runner) BaselineTo(ctx context.Context, toVersion string) (count int, err error) {
	if toVersion == "" {
		return 0, errors.New("baseline target version is required")
	}
	err = r.withMigrationLock(ctx, func(conn *sql.Conn) error {
		files, err := LoadFiles(r.Directory)
		if err != nil {
			return err
		}
		target := -1
		for i, file := range files {
			if file.Version == toVersion {
				target = i
				break
			}
		}
		if target < 0 {
			return fmt.Errorf("migration version %q not found", toVersion)
		}
		if err := r.ensureHistoryWith(ctx, conn); err != nil {
			return err
		}
		records, err := r.records(ctx, conn)
		if err != nil {
			return err
		}
		if err := validateRecords(files, records); err != nil {
			return fmt.Errorf("validate migration history: %w", err)
		}
		for _, record := range records {
			if record.Version > toVersion {
				return fmt.Errorf("migration %s is already recorded after baseline target %s", record.Version, toVersion)
			}
		}
		return r.baselineFiles(ctx, conn, files[:target+1], &count)
	})
	return count, err
}

func (r *Runner) baselineFiles(ctx context.Context, conn *sql.Conn, files []File, count *int) error {
	if err := r.ensureHistoryWith(ctx, conn); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin baseline transaction: %w", err)
	}
	defer tx.Rollback()
	query := fmt.Sprintf(`INSERT INTO %s
(version, name, checksum, baseline, status, direction)
VALUES ($1, $2, $3, true, 'baseline', 'up') ON CONFLICT (version) DO NOTHING`, r.historySQL)
	for _, file := range files {
		result, err := tx.ExecContext(ctx, query, file.Version, file.Name, file.Checksum)
		if err != nil {
			return fmt.Errorf("baseline %s: %w", file.Version, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count baselined migration %s: %w", file.Version, err)
		}
		*count += int(affected)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit baseline: %w", err)
	}
	return nil
}
