package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const starterConfig = `version: 1
default_environment: local

environments:
  local:
    url: ${DATABASE_URL}
    dev_url: ${DEV_DATABASE_URL}
    schema:
      # The order is significant. Add one SQL file per item.
      dir: internal/infrastructure/database/schema
      sources:
        - schema.sql
    migrations:
      # This directory remains compatible with Atlas migration files.
      dir: internal/infrastructure/database/migrations
      # Rollbacks stay outside the Atlas directory.
      down_dir: .schemy/down
    history_table: schemy.migrations
    post_generate:
      command: sqlc generate

  runtime:
    url: ${DATABASE_URL}
    migrations:
      dir: internal/infrastructure/database/migrations
      down_dir: .schemy/down
    history_table: schemy.migrations
`

func initialize(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.WriteFile(path, []byte(starterConfig), 0o644); err != nil {
		return err
	}
	for _, dir := range []string{"internal/infrastructure/database/schema", "internal/infrastructure/database/migrations", ".schemy/down"} {
		if err := os.MkdirAll(filepath.Join(filepath.Dir(path), dir), 0o755); err != nil {
			return err
		}
	}
	return nil
}
