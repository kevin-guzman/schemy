package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
)

var generatedStatementMarker = regexp.MustCompile(`(?m)^-- Statement [0-9]+\n`)

// ExecuteSQL keeps each pg-schema-diff statement separate. This is required
// for operations such as CREATE INDEX CONCURRENTLY, which PostgreSQL rejects
// inside the implicit transaction of a multi-statement query.
func ExecuteSQL(ctx context.Context, db *sql.DB, body string) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	parts := generatedStatementMarker.Split(body, -1)
	if len(parts) == 1 {
		_, err := conn.ExecContext(ctx, body)
		return err
	}
	for _, part := range parts[1:] {
		var ddl strings.Builder
		for _, line := range strings.SplitAfter(part, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "SET statement_timeout = ") || strings.HasPrefix(trimmed, "SET lock_timeout = ") {
				if _, err := conn.ExecContext(ctx, trimmed); err != nil {
					return fmt.Errorf("configure migration session: %w", err)
				}
				continue
			}
			ddl.WriteString(line)
		}
		if statement := strings.TrimSpace(ddl.String()); statement != "" {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	}
	return nil
}
