package schema

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/kevin-guzman/schemy/internal/migrate"
	pgdiff "github.com/stripe/pg-schema-diff/pkg/diff"
	"github.com/stripe/pg-schema-diff/pkg/tempdb"
)

type Differ struct {
	DB            *sql.DB
	Factory       tempdb.Factory
	DDL           []string
	Options       []pgdiff.PlanOpt
	current       pgdiff.SchemaSource
	temporaryBase *tempdb.Database
}

func Open(
	ctx context.Context,
	databaseURL, devURL string,
	sources []string,
	historyTable string,
	deferFunctionValidation bool,
) (*Differ, error) {
	if databaseURL == "" {
		return nil, fmt.Errorf("database url is empty")
	}
	if devURL == "" {
		return nil, fmt.Errorf("dev_url is required for temporary databases")
	}
	ddl, err := loadSources(sources)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to source database: %w", err)
	}
	factory, err := newFactory(ctx, devURL, deferFunctionValidation)
	if err != nil {
		db.Close()
		return nil, err
	}
	d := &Differ{
		DB:      db,
		Factory: factory,
		DDL:     ddl,
		current: pgdiff.DBSchemaSource(db),
	}

	d.Options = append(
		d.Options,
		pgdiff.WithExcludeSchemas("atlas_schema_revisions"),
	)

	if parts := strings.Split(historyTable, "."); len(parts) == 2 {
		d.Options = append(
			d.Options,
			pgdiff.WithExcludeSchemas(parts[0]),
		)
	}
	return d, nil
}

// OpenFromMigrations reconstructs the current state by applying all migrations
// to a temporary database. Generation therefore never depends on a mutable
// local or production database.
func OpenFromMigrations(
	ctx context.Context,
	devURL string,
	sources []string,
	migrationSQL []string,
	deferFunctionValidation bool,
) (*Differ, error) {
	if devURL == "" {
		return nil, fmt.Errorf("dev_url is required for temporary databases")
	}
	ddl, err := loadSources(sources)
	if err != nil {
		return nil, err
	}
	factory, err := newFactory(ctx, devURL, deferFunctionValidation)
	if err != nil {
		return nil, err
	}
	base, err := factory.Create(ctx)
	if err != nil {
		factory.Close()
		return nil, fmt.Errorf("create migration replay database: %w", err)
	}
	for i, statement := range migrationSQL {
		if err := migrate.ExecuteSQL(ctx, base.ConnPool, statement); err != nil {
			base.Close(ctx)
			factory.Close()
			return nil, fmt.Errorf("replay migration %d: %w", i+1, err)
		}
	}
	return &Differ{
		Factory:       factory,
		DDL:           ddl,
		current:       pgdiff.DBSchemaSource(base.ConnPool),
		temporaryBase: base,
		Options: []pgdiff.PlanOpt{
			pgdiff.WithGetSchemaOpts(
				base.ExcludeMetadataOptions...,
			),
			pgdiff.WithExcludeSchemas(
				"atlas_schema_revisions",
				"schemy",
			),
		},
	}, nil
}

func newFactory(
	ctx context.Context,
	devURL string,
	deferFunctionValidation bool,
) (tempdb.Factory, error) {

	devConfig, err := pgx.ParseConfig(devURL)
	if err != nil {
		return nil, fmt.Errorf("parse dev_url: %w", err)
	}

	factory, err := tempdb.NewOnInstanceFactory(
		ctx,
		func(ctx context.Context, name string) (*sql.DB, error) {
			cfg := devConfig.Copy()
			cfg.Database = name

			if deferFunctionValidation {
				if cfg.RuntimeParams == nil {
					cfg.RuntimeParams = make(map[string]string)
				}

				cfg.RuntimeParams["check_function_bodies"] = "off"
			}

			pool := stdlib.OpenDB(*cfg)
			pool.SetMaxOpenConns(5)

			if err := pool.PingContext(ctx); err != nil {
				pool.Close()
				return nil, err
			}

			return pool, nil
		},
	)

	if err != nil {
		return nil, fmt.Errorf(
			"create temporary database factory: %w",
			err,
		)
	}

	return factory, nil
}

func (d *Differ) Close() error {
	if d.temporaryBase != nil {
		if err := d.temporaryBase.Close(context.Background()); err != nil {
			return err
		}
	}
	errFactory := d.Factory.Close()
	var errDB error
	if d.DB != nil {
		errDB = d.DB.Close()
	}
	if errFactory != nil {
		return errFactory
	}
	return errDB
}

func (d *Differ) Plan(ctx context.Context) (pgdiff.Plan, error) {
	opts := append([]pgdiff.PlanOpt{pgdiff.WithTempDbFactory(d.Factory)}, d.Options...)
	return pgdiff.Generate(ctx, d.current, pgdiff.DDLSchemaSource(d.DDL), opts...)
}

func (d *Differ) ReversePlan(ctx context.Context) (pgdiff.Plan, error) {
	opts := append([]pgdiff.PlanOpt{pgdiff.WithTempDbFactory(d.Factory)}, d.Options...)
	return pgdiff.Generate(ctx, pgdiff.DDLSchemaSource(d.DDL), d.current, opts...)
}

func Render(plan pgdiff.Plan, deferFunctionValidation bool) string {
	var out strings.Builder

	for i, stmt := range plan.Statements {
		fmt.Fprintf(&out, "-- Statement %d\n", i+1)

		for _, hazard := range stmt.Hazards {
			fmt.Fprintf(
				&out,
				"-- Hazard %s: %s\n",
				hazard.Type,
				strings.ReplaceAll(hazard.Message, "\n", " "),
			)
		}

		fmt.Fprintf(
			&out,
			"SET statement_timeout = %d;\n",
			stmt.Timeout.Milliseconds(),
		)

		fmt.Fprintf(
			&out,
			"SET lock_timeout = %d;\n",
			stmt.LockTimeout.Milliseconds(),
		)

		ddl := strings.ToUpper(strings.TrimSpace(stmt.DDL))

		isRoutine := strings.HasPrefix(ddl, "CREATE FUNCTION ") ||
			strings.HasPrefix(ddl, "CREATE OR REPLACE FUNCTION ") ||
			strings.HasPrefix(ddl, "CREATE PROCEDURE ") ||
			strings.HasPrefix(ddl, "CREATE OR REPLACE PROCEDURE ")

		deferValidation := deferFunctionValidation && isRoutine

		if deferValidation {
			out.WriteString("SET check_function_bodies = off;\n")
		}

		out.WriteString(stmt.ToSQL())
		out.WriteString("\n")

		if deferValidation {
			out.WriteString("RESET check_function_bodies;\n")
		}

		out.WriteString("\n")
	}

	return out.String()
}

func loadSources(sources []string) ([]string, error) {
	var ddl []string
	for _, source := range sources {
		info, err := os.Stat(source)
		if err != nil {
			return nil, fmt.Errorf("schema source %q: %w", source, err)
		}
		var paths []string
		if info.IsDir() {
			err = filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
				if err == nil && !entry.IsDir() && strings.EqualFold(filepath.Ext(path), ".sql") {
					paths = append(paths, path)
				}
				return err
			})
			sort.Strings(paths)
		} else {
			paths = []string{source}
		}
		if err != nil {
			return nil, err
		}
		for _, path := range paths {
			body, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			ddl = append(ddl, string(body))
		}
	}
	if len(ddl) == 0 {
		return nil, fmt.Errorf("no SQL schema sources configured")
	}
	return ddl, nil
}
