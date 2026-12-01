package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/kevin-guzman/schemy/internal/buildinfo"
	"github.com/kevin-guzman/schemy/internal/config"
	"github.com/kevin-guzman/schemy/internal/migrate"
	"github.com/kevin-guzman/schemy/internal/schema"
	"github.com/spf13/cobra"
)

type app struct {
	configPath string
	envName    string
	out        io.Writer
}

func New() *cobra.Command {
	a := &app{out: os.Stdout}
	root := &cobra.Command{
		Use:           "schemy",
		Short:         "Declarative PostgreSQL schema migrations",
		Version:       buildinfo.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetVersionTemplate("schemy {{.Version}}\n")
	root.PersistentFlags().StringVarP(&a.configPath, "config", "c", config.DefaultFile, "configuration file")
	root.PersistentFlags().StringVarP(&a.envName, "env", "e", "", "configured environment")
	root.AddCommand(a.initCommand(), a.diffCommand(), a.generateCommand(), a.upCommand(), a.downCommand(), a.statusCommand(), a.validateCommand(), a.baselineCommand())
	return root
}

func (a *app) initCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Initialize a schemy project",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := initialize(a.configPath); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "Created %s\n", a.configPath)
			return nil
		},
	}
}

func (a *app) diffCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "diff",
		Short: "Show the SQL diff from the database to the declared schema",
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, env, name, err := a.environment()
			if err != nil {
				return err
			}
			differ, err := schema.Open(
				cmd.Context(),
				env.URL,
				env.DevURL,
				env.Schema.Sources,
				env.HistoryTable,
				env.Schema.DeferFunctionValidation,
			)
			if err != nil {
				return err
			}
			defer differ.Close()
			plan, err := differ.Plan(cmd.Context())
			if err != nil {
				return err
			}
			if len(plan.Statements) == 0 {
				fmt.Fprintf(a.out, "Environment %s is in sync.\n", name)
				return nil
			}
			fmt.Fprint(a.out, schema.Render(
				plan,
				env.Schema.DeferFunctionValidation,
			))
			return nil
		},
	}
}

func (a *app) generateCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "generate <name>",
		Short: "Generate an Atlas-compatible versioned migration",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, env, _, err := a.environment()
			if err != nil {
				return err
			}
			name, err := normalizeName(args[0])
			if err != nil {
				return err
			}
			if err := migrate.ValidateAtlasSum(env.Migrations.Dir); err != nil {
				return err
			}
			files, err := migrate.LoadFiles(env.Migrations.Dir)
			if err != nil {
				return err
			}
			migrationSQL := make([]string, 0, len(files))
			for _, file := range files {
				migrationSQL = append(migrationSQL, file.SQL)
			}
			differ, err := schema.OpenFromMigrations(
				cmd.Context(),
				env.DevURL,
				env.Schema.Sources,
				migrationSQL,
				env.Schema.DeferFunctionValidation,
			)
			if err != nil {
				return err
			}
			defer differ.Close()
			up, err := differ.Plan(cmd.Context())
			if err != nil {
				return err
			}
			if len(up.Statements) == 0 {
				return fmt.Errorf("schema has no changes")
			}
			down, err := differ.ReversePlan(cmd.Context())
			if err != nil {
				return fmt.Errorf("generate down migration: %w", err)
			}
			if err := os.MkdirAll(env.Migrations.Dir, 0o755); err != nil {
				return err
			}
			if err := os.MkdirAll(env.Migrations.DownDir, 0o755); err != nil {
				return err
			}
			version := time.Now().UTC().Format("20060102150405")
			filename := version + "_" + name + ".sql"
			upPath := filepath.Join(env.Migrations.Dir, filename)
			downPath := filepath.Join(env.Migrations.DownDir, filename)

			if err := writeNew(
				upPath,
				schema.Render(up, env.Schema.DeferFunctionValidation),
			); err != nil {
				return err
			}

			if err := writeNew(
				downPath,
				schema.Render(down, env.Schema.DeferFunctionValidation),
			); err != nil {
				return err
			}

			if err := migrate.WriteAtlasSum(env.Migrations.Dir); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "Generated %s\nGenerated %s\nUpdated %s\n", upPath, downPath, filepath.Join(env.Migrations.Dir, "atlas.sum"))
			if env.PostGenerate.Command != "" {
				if err := runPostGenerate(cmd.Context(), cfg.Root(), env.PostGenerate.Command, a.out); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func (a *app) upCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "up",
		Short: "Apply all pending migrations",
		RunE: func(cmd *cobra.Command, _ []string) error {
			runner, env, err := a.runner(cmd.Context())
			if err != nil {
				return err
			}
			defer runner.Close()
			if err := migrate.ValidateAtlasSum(env.Migrations.Dir); err != nil {
				return err
			}
			count, err := runner.Up(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Fprintf(a.out, "Applied %d migration(s).\n", count)
			return nil
		},
	}
}

func (a *app) downCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "down",
		Short: "Roll back the latest migration",
		RunE: func(cmd *cobra.Command, _ []string) error {
			runner, _, err := a.runner(cmd.Context())
			if err != nil {
				return err
			}
			defer runner.Close()
			migration, err := runner.Down(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Fprintf(a.out, "Rolled back %s_%s.\n", migration.Version, migration.Name)
			return nil
		},
	}
}

func (a *app) statusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show applied and pending migrations",
		RunE: func(cmd *cobra.Command, _ []string) error {
			runner, env, err := a.runner(cmd.Context())
			if err != nil {
				return err
			}
			defer runner.Close()
			files, err := migrate.LoadFiles(env.Migrations.Dir)
			if err != nil {
				return err
			}
			applied, err := runner.Applied(cmd.Context())
			if err != nil {
				return err
			}
			known := make(map[string]migrate.Applied, len(applied))
			for _, item := range applied {
				known[item.Version] = item
			}
			fmt.Fprintln(a.out, "STATUS\tVERSION\tNAME")
			for _, file := range files {
				status := "pending"
				if item, ok := known[file.Version]; ok {
					status = "applied"
					if item.Baseline {
						status = "baseline"
					}
					delete(known, file.Version)
				}
				fmt.Fprintf(a.out, "%s\t%s\t%s\n", status, file.Version, file.Name)
			}
			var missing []string
			for version := range known {
				missing = append(missing, version)
			}
			sort.Strings(missing)
			for _, version := range missing {
				fmt.Fprintf(a.out, "missing\t%s\t%s\n", version, known[version].Name)
			}
			return nil
		},
	}
}

func (a *app) validateCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "validate",
		Short: "Validate migration history and checksums",
		RunE: func(cmd *cobra.Command, _ []string) error {
			runner, env, err := a.runner(cmd.Context())
			if err != nil {
				return err
			}
			defer runner.Close()
			if err := migrate.ValidateAtlasSum(env.Migrations.Dir); err != nil {
				return err
			}
			if err := runner.Validate(cmd.Context()); err != nil {
				return err
			}
			fmt.Fprintln(a.out, "Migration history and checksums are valid.")
			return nil
		},
	}
}

func (a *app) baselineCommand() *cobra.Command {
	var toVersion string

	cmd := &cobra.Command{
		Use:   "baseline",
		Short: "Mark existing migrations as applied up to a version",
		Long: `Register migrations up to and including the specified
version as already applied, without executing their SQL.

Use this command only when the database already contains
the changes introduced by those migrations.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if toVersion == "" {
				return fmt.Errorf(
					"--to is required; specify the last applied migration version",
				)
			}

			runner, env, err := a.runner(cmd.Context())
			if err != nil {
				return err
			}
			defer runner.Close()

			if err := migrate.ValidateAtlasSum(
				env.Migrations.Dir,
			); err != nil {
				return err
			}

			count, err := runner.BaselineTo(
				cmd.Context(),
				toVersion,
			)
			if err != nil {
				return err
			}

			fmt.Fprintf(
				a.out,
				"Baselined %d migration(s) through version %s.\n",
				count,
				toVersion,
			)

			return nil
		},
	}

	cmd.Flags().StringVar(
		&toVersion,
		"to",
		"",
		"Last migration version to mark as applied (inclusive)",
	)

	return cmd
}

func (a *app) environment() (*config.Config, config.Environment, string, error) {
	cfg, err := config.Load(a.configPath)
	if err != nil {
		return nil, config.Environment{}, "", err
	}
	env, name, err := cfg.Environment(a.envName)
	return cfg, env, name, err
}

func (a *app) runner(ctx context.Context) (*migrate.Runner, config.Environment, error) {
	_, env, _, err := a.environment()
	if err != nil {
		return nil, config.Environment{}, err
	}
	runner, err := migrate.Open(ctx, env.URL, env.Migrations.Dir, env.Migrations.DownDir, env.HistoryTable)
	return runner, env, err
}

var migrationNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func normalizeName(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.ReplaceAll(name, "-", "_")
	name = strings.ReplaceAll(name, " ", "_")
	if !migrationNameRE.MatchString(name) {
		return "", fmt.Errorf("invalid migration name %q; use letters, digits, and underscores", name)
	}
	return name, nil
}

func writeNew(path, content string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if _, err := io.WriteString(f, content); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func runPostGenerate(ctx context.Context, dir, command string, output io.Writer) error {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = dir
	cmd.Stdout = output
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("post_generate command %q: %w", command, err)
	}
	return nil
}
