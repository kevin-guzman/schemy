package cli

import (
	"bytes"
	"context"
	"errors"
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
	return newCommand(os.Stdout)
}

func newCommand(output io.Writer) *cobra.Command {
	a := &app{out: output}
	root := &cobra.Command{
		Use:           "schemy",
		Short:         "Declarative PostgreSQL schema migrations",
		Version:       buildinfo.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(output)
	root.SetVersionTemplate("schemy {{.Version}}\n")
	root.PersistentFlags().StringVarP(&a.configPath, "config", "c", config.DefaultFile, "configuration file")
	root.PersistentFlags().StringVarP(&a.envName, "env", "e", "", "configured environment")
	root.AddCommand(a.versionCommand(), a.initCommand(), a.diffCommand(), a.generateCommand(), a.upCommand(), a.downCommand(), a.statusCommand(), a.validateCommand(), a.baselineCommand(), a.cloneCommand())
	return root
}

func (a *app) versionCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the schemy version",
		Args:  cobra.NoArgs,
		Run: func(_ *cobra.Command, _ []string) {
			fmt.Fprintf(a.out, "schemy %s\n", buildinfo.Version)
		},
	}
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
	var upOnly bool
	cmd := &cobra.Command{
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
			var downSQL string
			if !upOnly {
				down, err := differ.ReversePlan(cmd.Context())
				if err != nil {
					return fmt.Errorf("generate down migration: %w", err)
				}
				downSQL = schema.Render(down, env.Schema.DeferFunctionValidation)
			}
			version := nextMigrationVersion(time.Now().UTC(), files)
			filename := version + "_" + name + ".sql"
			upPath := filepath.Join(env.Migrations.Dir, filename)
			downPath := filepath.Join(env.Migrations.DownDir, filename)
			artifacts, err := prepareGeneratedArtifacts(
				env.Migrations.Dir,
				env.Migrations.DownDir,
				filename,
				schema.Render(up, env.Schema.DeferFunctionValidation),
				downSQL,
				!upOnly,
			)
			if err != nil {
				return err
			}
			defer artifacts.cleanup()
			if env.PostGenerate.Command != "" {
				if err := runPostGenerate(cmd.Context(), cfg.Root(), env.PostGenerate.Command, a.out); err != nil {
					return fmt.Errorf("%w; Schemy artifacts were not published, but external changes made by the command may remain", err)
				}
			}
			if err := artifacts.publish(); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "Generated %s\n", upPath)
			if !upOnly {
				fmt.Fprintf(a.out, "Generated %s\n", downPath)
			}
			fmt.Fprintf(a.out, "Updated %s\n", filepath.Join(env.Migrations.Dir, "atlas.sum"))
			return nil
		},
	}
	cmd.Flags().BoolVar(&upOnly, "up-only", false, "generate only the up migration")
	return cmd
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
					status = migrationStatus(item)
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
				item := known[version]
				fmt.Fprintf(a.out, "%s\t%s\t%s\n", missingMigrationStatus(item), version, item.Name)
			}
			return nil
		},
	}
}

func migrationStatus(item migrate.Applied) string {
	if item.Status == migrate.StatusRunning || item.Status == migrate.StatusFailed {
		return fmt.Sprintf("%s(%d/%d)", item.Status, item.CompletedStatements, item.TotalStatements)
	}
	return item.Status
}

func missingMigrationStatus(item migrate.Applied) string {
	if item.Status == migrate.StatusRunning || item.Status == migrate.StatusFailed {
		return "missing:" + migrationStatus(item)
	}
	return "missing"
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

func nextMigrationVersion(now time.Time, files []migrate.File) string {
	used := make(map[string]struct{}, len(files))
	maxVersion := ""
	for _, file := range files {
		used[file.Version] = struct{}{}
		if file.Version > maxVersion {
			maxVersion = file.Version
		}
	}
	version := now.UTC().Format("20060102150405")
	if version > maxVersion {
		return version
	}
	if parsed, err := time.Parse("20060102150405", maxVersion); err == nil {
		for {
			parsed = parsed.Add(time.Second)
			version = parsed.Format("20060102150405")
			if _, exists := used[version]; !exists {
				return version
			}
		}
	}
	// Atlas permits numeric versions that are not timestamps. Appending a digit
	// keeps the generated version numeric and strictly after the current maximum.
	return maxVersion + "1"
}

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
		_ = f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}

type pendingGeneratedArtifacts struct {
	stagedUp      string
	stagedDown    string
	stagedAtlas   string
	upPath        string
	downPath      string
	atlasPath     string
	originalAtlas []byte
	hadAtlas      bool
	includeDown   bool
}

func prepareGeneratedArtifacts(migrationsDir, downDir, filename, up, down string, includeDown bool) (artifacts *pendingGeneratedArtifacts, err error) {
	if err := os.MkdirAll(migrationsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create migrations directory: %w", err)
	}
	if includeDown {
		if err := os.MkdirAll(downDir, 0o755); err != nil {
			return nil, fmt.Errorf("create down migrations directory: %w", err)
		}
	}
	artifacts = &pendingGeneratedArtifacts{
		upPath:      filepath.Join(migrationsDir, filename),
		downPath:    filepath.Join(downDir, filename),
		atlasPath:   filepath.Join(migrationsDir, "atlas.sum"),
		includeDown: includeDown,
	}
	if err := requireMissing(artifacts.upPath); err != nil {
		return nil, err
	}
	if includeDown {
		if err := requireMissing(artifacts.downPath); err != nil {
			return nil, err
		}
	}

	defer func() {
		if err != nil {
			artifacts.cleanup()
		}
	}()
	if artifacts.stagedUp, err = stageFile(migrationsDir, ".schemy-up-*.tmp", up); err != nil {
		return nil, err
	}
	if includeDown {
		if artifacts.stagedDown, err = stageFile(downDir, ".schemy-down-*.tmp", down); err != nil {
			return nil, err
		}
	}

	if _, statErr := os.Stat(artifacts.atlasPath); statErr == nil {
		artifacts.hadAtlas = true
		artifacts.originalAtlas, err = os.ReadFile(artifacts.atlasPath)
		if err != nil {
			return nil, fmt.Errorf("read existing atlas.sum: %w", err)
		}
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("inspect atlas.sum: %w", statErr)
	}

	sumDir, err := os.MkdirTemp("", "schemy-generate-sum-")
	if err != nil {
		return nil, fmt.Errorf("create atlas.sum staging directory: %w", err)
	}
	defer os.RemoveAll(sumDir)
	files, err := migrate.LoadFiles(migrationsDir)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if err := writeNew(filepath.Join(sumDir, filepath.Base(file.Path)), file.SQL); err != nil {
			return nil, err
		}
	}
	if err := writeNew(filepath.Join(sumDir, filename), up); err != nil {
		return nil, err
	}
	if err := migrate.WriteAtlasSum(sumDir); err != nil {
		return nil, err
	}
	sum, err := os.ReadFile(filepath.Join(sumDir, "atlas.sum"))
	if err != nil {
		return nil, fmt.Errorf("read staged atlas.sum: %w", err)
	}
	artifacts.stagedAtlas, err = stageFile(migrationsDir, ".schemy-atlas-*.tmp", string(sum))
	if err != nil {
		return nil, err
	}
	return artifacts, nil
}

func stageFile(dir, pattern, content string) (path string, err error) {
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", fmt.Errorf("create staged artifact: %w", err)
	}
	path = file.Name()
	defer func() {
		if err != nil {
			file.Close()
			os.Remove(path)
		}
	}()
	if err = file.Chmod(0o644); err != nil {
		return "", fmt.Errorf("set staged artifact permissions: %w", err)
	}
	if _, err = io.WriteString(file, content); err != nil {
		return "", fmt.Errorf("write staged artifact: %w", err)
	}
	if err = file.Sync(); err != nil {
		return "", fmt.Errorf("sync staged artifact: %w", err)
	}
	if err = file.Close(); err != nil {
		return "", fmt.Errorf("close staged artifact: %w", err)
	}
	return path, nil
}

func requireMissing(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("refusing to overwrite existing file %s", path)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect output path %s: %w", path, err)
	}
	return nil
}

func (artifacts *pendingGeneratedArtifacts) publish() error {
	if err := requireMissing(artifacts.upPath); err != nil {
		return err
	}
	if artifacts.includeDown {
		if err := requireMissing(artifacts.downPath); err != nil {
			return err
		}
	}
	currentAtlas, err := os.ReadFile(artifacts.atlasPath)
	if artifacts.hadAtlas {
		if err != nil {
			return fmt.Errorf("atlas.sum changed while running post_generate: %w", err)
		}
		if !bytes.Equal(currentAtlas, artifacts.originalAtlas) {
			return errors.New("atlas.sum changed while running post_generate; refusing to overwrite it")
		}
	} else if err == nil {
		return errors.New("atlas.sum was created while running post_generate; refusing to overwrite it")
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect atlas.sum before publication: %w", err)
	}

	publishedUp := false
	publishedDown := false
	backupAtlas := ""
	atlasBackedUp := false
	rollback := func() {
		if publishedDown {
			_ = os.Remove(artifacts.downPath)
		}
		if publishedUp {
			_ = os.Remove(artifacts.upPath)
		}
		if atlasBackedUp {
			_ = os.Remove(artifacts.atlasPath)
			_ = os.Rename(backupAtlas, artifacts.atlasPath)
		}
	}
	if err := os.Rename(artifacts.stagedUp, artifacts.upPath); err != nil {
		return fmt.Errorf("publish up migration: %w", err)
	}
	publishedUp = true
	artifacts.stagedUp = ""
	if artifacts.includeDown {
		if err := os.Rename(artifacts.stagedDown, artifacts.downPath); err != nil {
			rollback()
			return fmt.Errorf("publish down migration: %w", err)
		}
		publishedDown = true
		artifacts.stagedDown = ""
	}
	if artifacts.hadAtlas {
		backup, err := os.CreateTemp(filepath.Dir(artifacts.atlasPath), ".schemy-atlas-backup-*.tmp")
		if err != nil {
			rollback()
			return fmt.Errorf("reserve atlas.sum backup: %w", err)
		}
		backupAtlas = backup.Name()
		if err := backup.Close(); err != nil {
			rollback()
			return fmt.Errorf("close atlas.sum backup: %w", err)
		}
		if err := os.Remove(backupAtlas); err != nil {
			rollback()
			return fmt.Errorf("prepare atlas.sum backup: %w", err)
		}
		if err := os.Rename(artifacts.atlasPath, backupAtlas); err != nil {
			_ = os.Remove(backupAtlas)
			rollback()
			return fmt.Errorf("backup atlas.sum: %w", err)
		}
		atlasBackedUp = true
	}
	if err := os.Rename(artifacts.stagedAtlas, artifacts.atlasPath); err != nil {
		rollback()
		return fmt.Errorf("publish atlas.sum: %w", err)
	}
	artifacts.stagedAtlas = ""
	if backupAtlas != "" {
		_ = os.Remove(backupAtlas)
	}
	return nil
}

func (artifacts *pendingGeneratedArtifacts) cleanup() {
	for _, path := range []string{artifacts.stagedUp, artifacts.stagedDown, artifacts.stagedAtlas} {
		if path != "" {
			_ = os.Remove(path)
		}
	}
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
