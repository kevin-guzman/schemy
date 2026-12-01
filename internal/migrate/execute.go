package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var (
	generatedStatementMarker  = regexp.MustCompile(`(?m)^-- Statement [0-9]+\r?\n`)
	nonTransactionalDirective = regexp.MustCompile(`(?im)^\s*--\s*schemy:nontransactional\s*$`)
	createIndexConcurrently   = regexp.MustCompile(`(?is)\bCREATE\s+(?:UNIQUE\s+)?INDEX\s+CONCURRENTLY\b`)
	dropIndexConcurrently     = regexp.MustCompile(`(?is)\bDROP\s+INDEX\s+CONCURRENTLY\b`)
)

type sqlStatement struct {
	setup            []string
	ddl              string
	resetFunctionSQL bool
	nonTransactional bool
}

type contextExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// ExecuteSQL executes a migration without recording history. Generated
// migrations are atomic unless they contain a PostgreSQL operation which is
// forbidden in a transaction block.
func ExecuteSQL(ctx context.Context, db *sql.DB, body string) error {
	statements := parseStatements(body)
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Close()
	defer resetSession(conn)

	if hasNonTransactionalStatement(statements) {
		return executeStatements(ctx, conn, statements, 0)
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration transaction: %w", err)
	}
	defer tx.Rollback()
	if err := executeStatements(ctx, tx, statements, 0); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration transaction: %w", err)
	}
	return nil
}

func parseStatements(body string) []sqlStatement {
	forcedNonTransactional := nonTransactionalDirective.MatchString(body)
	parts := generatedStatementMarker.Split(body, -1)
	if len(parts) == 1 {
		return []sqlStatement{{
			ddl:              body,
			nonTransactional: forcedNonTransactional || isNonTransactional(body),
		}}
	}

	statements := make([]sqlStatement, 0, len(parts)-1)
	for _, part := range parts[1:] {
		lines := strings.Split(part, "\n")
		var setup, ddl []string
		startedDDL := false
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if !startedDDL && (trimmed == "" || strings.HasPrefix(trimmed, "--")) {
				continue
			}
			if !startedDDL && isSessionSetup(trimmed) {
				setup = append(setup, trimmed)
				continue
			}
			startedDDL = true
			ddl = append(ddl, line)
		}

		end := len(ddl) - 1
		for end >= 0 && strings.TrimSpace(ddl[end]) == "" {
			end--
		}
		resetFunctionSQL := false
		if end >= 0 && strings.TrimSpace(ddl[end]) == "RESET check_function_bodies;" {
			resetFunctionSQL = true
			end--
		}
		statement := ""
		if end >= 0 {
			statement = strings.TrimSpace(strings.Join(ddl[:end+1], "\n"))
		}
		statements = append(statements, sqlStatement{
			setup:            setup,
			ddl:              statement,
			resetFunctionSQL: resetFunctionSQL,
			nonTransactional: forcedNonTransactional || isNonTransactional(statement),
		})
	}
	return statements
}

func isSessionSetup(statement string) bool {
	return strings.HasPrefix(statement, "SET statement_timeout = ") ||
		strings.HasPrefix(statement, "SET lock_timeout = ") ||
		statement == "SET check_function_bodies = off;"
}

func isNonTransactional(statement string) bool {
	return createIndexConcurrently.MatchString(statement) ||
		dropIndexConcurrently.MatchString(statement)
}

func hasNonTransactionalStatement(statements []sqlStatement) bool {
	for _, statement := range statements {
		if statement.nonTransactional {
			return true
		}
	}
	return false
}

func executeStatements(ctx context.Context, exec contextExecutor, statements []sqlStatement, start int) error {
	for i := start; i < len(statements); i++ {
		if err := executeStatement(ctx, exec, statements[i], i); err != nil {
			return err
		}
	}
	return nil
}

func executeStatement(ctx context.Context, exec contextExecutor, statement sqlStatement, index int) error {
	for _, setup := range statement.setup {
		if _, err := exec.ExecContext(ctx, setup); err != nil {
			return fmt.Errorf("configure statement %d: %w", index+1, err)
		}
	}
	if statement.ddl != "" {
		if _, err := exec.ExecContext(ctx, statement.ddl); err != nil {
			return fmt.Errorf("execute statement %d: %w", index+1, err)
		}
	}
	if statement.resetFunctionSQL {
		if _, err := exec.ExecContext(ctx, "RESET check_function_bodies"); err != nil {
			return fmt.Errorf("reset function validation after statement %d: %w", index+1, err)
		}
	}
	return nil
}

func resetSession(conn *sql.Conn) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, statement := range []string{
		"RESET check_function_bodies",
		"RESET statement_timeout",
		"RESET lock_timeout",
	} {
		_, _ = conn.ExecContext(cleanupCtx, statement)
	}
}
