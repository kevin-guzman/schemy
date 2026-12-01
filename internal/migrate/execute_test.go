package migrate

import (
	"regexp"
	"testing"
)

func TestGeneratedStatementMarker(t *testing.T) {
	body := "-- Statement 1\nSET statement_timeout = 3;\nSELECT 1;\n\n-- Statement 2\nSELECT 2;\n"
	parts := generatedStatementMarker.Split(body, -1)
	if len(parts) != 3 {
		t.Fatalf("expected 3 parts, got %d: %#v", len(parts), parts)
	}
	if !regexp.MustCompile(`SELECT 2`).MatchString(parts[2]) {
		t.Fatalf("unexpected last part: %q", parts[2])
	}
}

func TestParseStatementsPreservesSettingsAndDetectsConcurrentIndex(t *testing.T) {
	body := `-- Statement 1
-- Hazard ACQUIRES_ACCESS_EXCLUSIVE_LOCK: probe
SET statement_timeout = 1000;
SET lock_timeout = 200;
ALTER TABLE contact ADD COLUMN probe text;

-- Statement 2
SET statement_timeout = 0;
SET lock_timeout = 0;
CREATE UNIQUE INDEX CONCURRENTLY idx_contact_probe ON contact (probe);
`
	statements := parseStatements(body)
	if len(statements) != 2 {
		t.Fatalf("got %d statements", len(statements))
	}
	if len(statements[0].setup) != 2 || statements[0].nonTransactional {
		t.Fatalf("unexpected first statement: %#v", statements[0])
	}
	if !statements[1].nonTransactional || !hasNonTransactionalStatement(statements) {
		t.Fatalf("concurrent index was not detected: %#v", statements[1])
	}
}

func TestManualMigrationRemainsOneTransactionalStatement(t *testing.T) {
	statements := parseStatements("CREATE TABLE one (id int);\nCREATE TABLE two (id int);\n")
	if len(statements) != 1 || statements[0].nonTransactional {
		t.Fatalf("manual migration changed shape: %#v", statements)
	}
}

func TestExplicitNonTransactionalDirective(t *testing.T) {
	statements := parseStatements("-- schemy:nontransactional\nREINDEX INDEX CONCURRENTLY example_idx;\n")
	if len(statements) != 1 || !statements[0].nonTransactional {
		t.Fatalf("directive was not honored: %#v", statements)
	}
}
