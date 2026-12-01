
package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var generatedStatementMarker = regexp.MustCompile(`(?m)^-- Statement [0-9]+\n`)

// ExecuteSQL keeps each pg-schema-diff statement separate.
// Required for operations such as CREATE INDEX CONCURRENTLY.
func ExecuteSQL(ctx context.Context, db *sql.DB, body string) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	// Restore session settings even if a migration fails.
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(
			context.Background(),
			3*time.Second,
		)
		defer cancel()

		for _, stmt := range []string{
			"RESET check_function_bodies",
			"RESET statement_timeout",
			"RESET lock_timeout",
		} {
			_, _ = conn.ExecContext(cleanupCtx, stmt)
		}
	}()

	parts := generatedStatementMarker.Split(body, -1)

	// Preserve support for manually written SQL migrations.
	if len(parts) == 1 {
		_, err := conn.ExecContext(ctx, body)
		return err
	}

	for i, part := range parts[1:] {
		lines := strings.Split(part, "\n")
		var ddl []string
		startedDDL := false

		for _, line := range lines {
			trimmed := strings.TrimSpace(line)

			// Ignore generated comments before the DDL.
			if !startedDDL &&
				(trimmed == "" || strings.HasPrefix(trimmed, "--")) {
				continue
			}

			// Execute session settings before the DDL.
			if !startedDDL && (
				strings.HasPrefix(trimmed, "SET statement_timeout = ") ||
				strings.HasPrefix(trimmed, "SET lock_timeout = ") ||
				trimmed == "SET check_function_bodies = off;") {

				if _, err := conn.ExecContext(ctx, trimmed); err != nil {
					return fmt.Errorf(
						"configure statement %d: %w",
						i+1,
						err,
					)
				}
				continue
			}

			startedDDL = true
			ddl = append(ddl, line)
		}

		// Detect a RESET appended after the DDL.
		end := len(ddl) - 1
		for end >= 0 && strings.TrimSpace(ddl[end]) == "" {
			end--
		}

		resetFunctionValidation := false

		if end >= 0 &&
			strings.TrimSpace(ddl[end]) == "RESET check_function_bodies;" {
			resetFunctionValidation = true
			end--
		}

		// Execute only the DDL statement.
		if end >= 0 {
			statement := strings.TrimSpace(
				strings.Join(ddl[:end+1], "\n"),
			)

			if statement != "" {
				if _, err := conn.ExecContext(ctx, statement); err != nil {
					return fmt.Errorf(
						"execute statement %d: %w",
						i+1,
						err,
					)
				}
			}
		}

		// Restore function validation after the DDL.
		if resetFunctionValidation {
			if _, err := conn.ExecContext(
				ctx,
				"RESET check_function_bodies",
			); err != nil {
				return fmt.Errorf(
					"reset function validation: %w",
					err,
				)
			}
		}
	}

	return nil
}
