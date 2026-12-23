package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kevin-guzman/schemy/internal/migrate"
)

func TestMigrationStatusShowsPartialProgress(t *testing.T) {
	got := migrationStatus(migrate.Applied{
		Status:              migrate.StatusFailed,
		CompletedStatements: 1,
		TotalStatements:     2,
	})
	if got != "failed(1/2)" {
		t.Fatalf("migrationStatus() = %q", got)
	}
}

func TestMissingMigrationStatusPreservesPartialState(t *testing.T) {
	got := missingMigrationStatus(migrate.Applied{
		Status:              migrate.StatusRunning,
		CompletedStatements: 1,
		TotalStatements:     3,
	})
	if got != "missing:running(1/3)" {
		t.Fatalf("missingMigrationStatus() = %q", got)
	}
}

func TestNextMigrationVersionAvoidsSameSecondCollision(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)
	files := []migrate.File{{Version: "20261201123000"}, {Version: "20261201123001"}}
	if got := nextMigrationVersion(now, files); got != "20261201123002" {
		t.Fatalf("nextMigrationVersion() = %q", got)
	}
}

func TestNextMigrationVersionSortsAfterFutureMigration(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)
	files := []migrate.File{{Version: "20270102030405"}}
	if got := nextMigrationVersion(now, files); got != "20270102030406" {
		t.Fatalf("nextMigrationVersion() = %q", got)
	}
}

func TestNextMigrationVersionSupportsNonTimestampAtlasVersion(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 30, 0, 0, time.UTC)
	files := []migrate.File{{Version: "99999999999999"}}
	if got := nextMigrationVersion(now, files); got != "999999999999991" {
		t.Fatalf("nextMigrationVersion() = %q", got)
	}
}

func TestPostGenerateSuccessPublishesArtifacts(t *testing.T) {
	migrations := t.TempDir()
	down := t.TempDir()
	artifacts, err := prepareGeneratedArtifacts(
		migrations,
		down,
		"20260101000000_init.sql",
		"CREATE TABLE example (id integer);\n",
		"DROP TABLE example;\n",
		true,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.cleanup()
	var output bytes.Buffer
	if err := runPostGenerate(context.Background(), migrations, "printf success", &output); err != nil {
		t.Fatal(err)
	}
	if output.String() != "success" {
		t.Fatalf("post_generate output = %q", output.String())
	}
	if err := artifacts.publish(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{artifacts.upPath, artifacts.downPath, artifacts.atlasPath} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("published artifact %s: %v", path, err)
		}
	}
}

func TestPostGenerateFailuresLeaveSchemyArtifactsUnpublished(t *testing.T) {
	tests := []struct {
		name    string
		command string
	}{
		{name: "non-zero exit", command: "exit 9"},
		{name: "missing command", command: "schemy-command-that-does-not-exist"},
		{name: "changes external output then fails", command: "printf changed > generated.out; exit 4"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			migrations := filepath.Join(root, "migrations")
			down := filepath.Join(root, ".schemy", "down")
			artifacts, err := prepareGeneratedArtifacts(
				migrations,
				down,
				"20260101000000_probe.sql",
				"SELECT 1;\n",
				"SELECT 2;\n",
				true,
			)
			if err != nil {
				t.Fatal(err)
			}
			defer artifacts.cleanup()
			err = runPostGenerate(context.Background(), root, test.command, &bytes.Buffer{})
			if err == nil {
				t.Fatal("post_generate unexpectedly succeeded")
			}
			if !strings.Contains(err.Error(), "post_generate") {
				t.Fatalf("error lacks context: %v", err)
			}
			for _, path := range []string{artifacts.upPath, artifacts.downPath, artifacts.atlasPath} {
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Errorf("Schemy artifact was published after failure: %s", path)
				}
			}
			if test.name == "changes external output then fails" {
				body, readErr := os.ReadFile(filepath.Join(root, "generated.out"))
				if readErr != nil || string(body) != "changed" {
					t.Fatalf("external output should remain: %q, %v", body, readErr)
				}
			}
		})
	}
}

func TestPublishRefusesFilesCreatedByPostGenerate(t *testing.T) {
	migrations := t.TempDir()
	down := t.TempDir()
	artifacts, err := prepareGeneratedArtifacts(migrations, down, "20260101000000_probe.sql", "SELECT 1;\n", "SELECT 2;\n", true)
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.cleanup()
	if err := os.WriteFile(artifacts.upPath, []byte("external"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := artifacts.publish(); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("expected overwrite protection, got %v", err)
	}
	body, err := os.ReadFile(artifacts.upPath)
	if err != nil || string(body) != "external" {
		t.Fatalf("existing output changed: %q, %v", body, err)
	}
}

func TestUpOnlyPublishesWithoutDownMigration(t *testing.T) {
	root := t.TempDir()
	migrations := filepath.Join(root, "migrations")
	down := filepath.Join(root, ".schemy", "down")
	artifacts, err := prepareGeneratedArtifacts(
		migrations,
		down,
		"20260101000000_probe.sql",
		"SELECT 1;\n",
		"",
		false,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.cleanup()
	if err := artifacts.publish(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{artifacts.upPath, artifacts.atlasPath} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("published artifact %s: %v", path, err)
		}
	}
	if _, err := os.Stat(down); !os.IsNotExist(err) {
		t.Fatalf("down directory should not be created, got %v", err)
	}
}
