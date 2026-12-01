package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

var postgresTestSequence atomic.Uint64

func postgresTestURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("SCHEMY_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SCHEMY_TEST_DATABASE_URL is not set")
	}
	return url
}

func newPostgresRunner(t *testing.T, migration string) (*Runner, string, string) {
	t.Helper()
	url := postgresTestURL(t)
	suffix := postgresTestSequence.Add(1)
	schema := fmt.Sprintf("schemy_test_%d", suffix)
	table := fmt.Sprintf("schemy_probe_%d", suffix)
	dir := t.TempDir()
	downDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "20260101000000_probe.sql"), []byte(strings.ReplaceAll(migration, "{{TABLE}}", table)), 0o600); err != nil {
		t.Fatal(err)
	}
	runner, err := Open(context.Background(), url, dir, downDir, schema+".migrations")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = runner.DB.ExecContext(context.Background(), "DROP TABLE IF EXISTS "+table+" CASCADE")
		_, _ = runner.DB.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		_ = runner.Close()
	})
	return runner, schema, table
}

func TestTransactionalMigrationAndIdempotentUp(t *testing.T) {
	runner, _, table := newPostgresRunner(t, "CREATE TABLE {{TABLE}} (id integer PRIMARY KEY);\n")
	count, err := runner.Up(context.Background())
	if err != nil || count != 1 {
		t.Fatalf("first Up() = %d, %v", count, err)
	}
	count, err = runner.Up(context.Background())
	if err != nil || count != 0 {
		t.Fatalf("second Up() = %d, %v", count, err)
	}
	var exists bool
	if err := runner.DB.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil || !exists {
		t.Fatalf("table was not created: exists=%v err=%v", exists, err)
	}
}

func TestManualMultiStatementMigrationIsAtomic(t *testing.T) {
	runner, _, table := newPostgresRunner(t, `CREATE TABLE {{TABLE}} (id integer);
ALTER TABLE {{TABLE}} ADD COLUMN label text;
`)
	if count, err := runner.Up(context.Background()); err != nil || count != 1 {
		t.Fatalf("Up() = %d, %v", count, err)
	}
	var exists bool
	query := `SELECT EXISTS (SELECT 1 FROM pg_attribute
WHERE attrelid = $1::regclass AND attname = 'label' AND NOT attisdropped)`
	if err := runner.DB.QueryRow(query, table).Scan(&exists); err != nil || !exists {
		t.Fatalf("manual second statement missing: exists=%v err=%v", exists, err)
	}
}

func TestTransactionalFailureRollsBackEarlierStatement(t *testing.T) {
	runner, _, table := newPostgresRunner(t, `-- Statement 1
CREATE TABLE {{TABLE}} (id integer PRIMARY KEY);

-- Statement 2
ALTER TABLE table_that_does_not_exist ADD COLUMN nope integer;
`)
	if _, err := runner.Up(context.Background()); err == nil || !strings.Contains(err.Error(), "statement 2") {
		t.Fatalf("expected second statement failure, got %v", err)
	}
	var exists bool
	if err := runner.DB.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("first statement survived the failed transaction")
	}
	records, err := runner.Applied(context.Background())
	if err != nil || len(records) != 0 {
		t.Fatalf("failed transactional migration was recorded: %#v, %v", records, err)
	}
}

func TestHistoryInsertFailureRollsBackSchema(t *testing.T) {
	runner, schema, table := newPostgresRunner(t, "CREATE TABLE {{TABLE}} (id integer);\n")
	if _, err := runner.Applied(context.Background()); err != nil {
		t.Fatal(err)
	}
	function := schema + ".reject_history_insert"
	if _, err := runner.DB.Exec(`CREATE FUNCTION ` + function + `() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'history insert rejected'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.DB.Exec(`CREATE TRIGGER reject_insert BEFORE INSERT ON ` + schema + `.migrations
FOR EACH ROW EXECUTE FUNCTION ` + function + `()`); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Up(context.Background()); err == nil || !strings.Contains(err.Error(), "record migration history") {
		t.Fatalf("expected history failure, got %v", err)
	}
	var exists bool
	if err := runner.DB.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil || exists {
		t.Fatalf("schema survived history failure: exists=%v err=%v", exists, err)
	}
}

func TestChecksumModificationIsRejected(t *testing.T) {
	runner, _, _ := newPostgresRunner(t, "SELECT 1;\n")
	if _, err := runner.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(runner.Directory, "20260101000000_probe.sql")
	if err := os.WriteFile(path, []byte("SELECT 2;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Up(context.Background()); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
}

func TestExistingHistoryTableIsUpgradedIdempotently(t *testing.T) {
	runner, schema, _ := newPostgresRunner(t, "SELECT 1;\n")
	file, err := LoadFiles(runner.Directory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.DB.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.DB.Exec(`CREATE TABLE ` + schema + `.migrations (
version text PRIMARY KEY, name text NOT NULL, checksum char(64) NOT NULL,
applied_at timestamptz NOT NULL DEFAULT now(), execution_time_ms bigint NOT NULL DEFAULT 0,
baseline boolean NOT NULL DEFAULT false)`); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.DB.Exec(`INSERT INTO `+schema+`.migrations
(version, name, checksum, baseline) VALUES ($1, $2, $3, true)`, file[0].Version, file[0].Name, file[0].Checksum); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		records, err := runner.Applied(context.Background())
		if err != nil || len(records) != 1 {
			t.Fatalf("Applied() pass %d = %#v, %v", i+1, records, err)
		}
		if records[0].Status != StatusBaseline || !records[0].Baseline {
			t.Fatalf("legacy baseline state was not preserved: %#v", records[0])
		}
	}
}

func TestNonTransactionalFailureIsVisibleAndResumes(t *testing.T) {
	runner, _, table := newPostgresRunner(t, `-- Statement 1
ALTER TABLE {{TABLE}} ADD COLUMN schemy_atomic_probe text;

-- Statement 2
CREATE INDEX CONCURRENTLY idx_{{TABLE}}_probe ON {{TABLE}} (schemy_atomic_probe);
`)
	if _, err := runner.DB.Exec(`CREATE TABLE ` + table + ` (id integer, other text)`); err != nil {
		t.Fatal(err)
	}
	index := "idx_" + table + "_probe"
	if _, err := runner.DB.Exec(`CREATE INDEX ` + index + ` ON ` + table + ` (other)`); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Up(context.Background()); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected index collision, got %v", err)
	}
	records, err := runner.Applied(context.Background())
	if err != nil || len(records) != 1 {
		t.Fatalf("partial record = %#v, %v", records, err)
	}
	record := records[0]
	if record.Status != StatusFailed || record.CompletedStatements != 1 || record.TotalStatements != 2 || record.CurrentStatement != 2 {
		t.Fatalf("unexpected partial state: %#v", record)
	}
	if err := runner.Validate(context.Background()); err == nil || !strings.Contains(err.Error(), "is failed") {
		t.Fatalf("validate accepted partial migration: %v", err)
	}
	if _, err := runner.DB.Exec(`DROP INDEX ` + index); err != nil {
		t.Fatal(err)
	}
	count, err := runner.Up(context.Background())
	if err != nil || count != 1 {
		t.Fatalf("resume Up() = %d, %v", count, err)
	}
	if err := runner.Validate(context.Background()); err != nil {
		t.Fatal(err)
	}
	var indexedColumn string
	query := `SELECT a.attname FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
WHERE c.relname = $1`
	if err := runner.DB.QueryRow(query, index).Scan(&indexedColumn); err != nil || indexedColumn != "schemy_atomic_probe" {
		t.Fatalf("resumed index column = %q, %v", indexedColumn, err)
	}
}

func TestConcurrentRunnersApplyMigrationOnce(t *testing.T) {
	const gateKey int64 = 7723419981
	runner1, schema, _ := newPostgresRunner(t, fmt.Sprintf(`-- Statement 1
SELECT pg_advisory_lock(%d);

-- Statement 2
SELECT pg_advisory_unlock(%d);
`, gateKey, gateKey))
	runner2, err := Open(context.Background(), postgresTestURL(t), runner1.Directory, runner1.DownDir, schema+".migrations")
	if err != nil {
		t.Fatal(err)
	}
	defer runner2.Close()
	gate, err := runner1.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	if _, err := gate.ExecContext(context.Background(), `SELECT pg_advisory_lock($1)`, gateKey); err != nil {
		t.Fatal(err)
	}
	type result struct {
		count int
		err   error
	}
	first := make(chan result, 1)
	second := make(chan result, 1)
	go func() { count, err := runner1.Up(context.Background()); first <- result{count, err} }()
	waitUntilLockHeld(t, runner1.DB, runner1.lockKey)
	go func() { count, err := runner2.Up(context.Background()); second <- result{count, err} }()
	waitForAdvisoryWait(t, runner1.DB)
	if _, err := gate.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, gateKey); err != nil {
		t.Fatal(err)
	}
	a, b := <-first, <-second
	if a.err != nil || b.err != nil || a.count+b.count != 1 {
		t.Fatalf("concurrent results: %#v %#v", a, b)
	}
}

func TestAdvisoryLockReleasedAfterError(t *testing.T) {
	runner, _, _ := newPostgresRunner(t, "SELECT * FROM object_that_does_not_exist;\n")
	if _, err := runner.Up(context.Background()); err == nil {
		t.Fatal("expected migration failure")
	}
	conn, err := runner.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var acquired bool
	if err := conn.QueryRowContext(context.Background(), `SELECT pg_try_advisory_lock($1)`, runner.lockKey).Scan(&acquired); err != nil {
		t.Fatal(err)
	}
	if !acquired {
		t.Fatal("migration advisory lock remained held after failure")
	}
	if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, runner.lockKey); err != nil {
		t.Fatal(err)
	}
}

func TestDownAndBaselineWaitForAdvisoryLock(t *testing.T) {
	t.Run("down", func(t *testing.T) {
		runner, _, table := newPostgresRunner(t, "CREATE TABLE {{TABLE}} (id integer);\n")
		if err := os.WriteFile(filepath.Join(runner.DownDir, "20260101000000_probe.sql"), []byte("DROP TABLE "+table+";\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := runner.Up(context.Background()); err != nil {
			t.Fatal(err)
		}
		holdAndAssertWait(t, runner, func() error {
			_, err := runner.Down(context.Background())
			return err
		})
	})
	t.Run("baseline", func(t *testing.T) {
		runner, _, _ := newPostgresRunner(t, "SELECT 1;\n")
		holdAndAssertWait(t, runner, func() error {
			_, err := runner.BaselineTo(context.Background(), "20260101000000")
			return err
		})
	})
}

func holdAndAssertWait(t *testing.T, runner *Runner, operation func() error) {
	t.Helper()
	conn, err := runner.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_lock($1)`, runner.lockKey); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- operation() }()
	waitForAdvisoryWait(t, runner.DB)
	select {
	case err := <-done:
		t.Fatalf("operation did not wait for advisory lock: %v", err)
	default:
	}
	if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, runner.lockKey); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func waitUntilLockHeld(t *testing.T, db *sql.DB, key int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var acquired bool
		err = conn.QueryRowContext(context.Background(), `SELECT pg_try_advisory_lock($1)`, key).Scan(&acquired)
		if err == nil && acquired {
			_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, key)
		}
		conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !acquired {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("timed out waiting for advisory lock to be held")
}

func waitForAdvisoryWait(t *testing.T, db *sql.DB) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		err := db.QueryRow(`SELECT count(*) FROM pg_stat_activity
WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		runtime.Gosched()
	}
	t.Fatal("timed out waiting for an observable advisory-lock waiter")
}
