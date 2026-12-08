package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAndResolveEnvironment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DefaultFile)
	if err := os.WriteFile(path, []byte(`version: 1
default_environment: local
environments:
  local:
    url: ${SCHEMY_TEST_URL}
    schema:
      sources: [schema/a.sql]
    migrations:
      dir: migrations
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCHEMY_TEST_URL", "postgres://test")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	env, name, err := cfg.Environment("")
	if err != nil {
		t.Fatal(err)
	}
	if name != "local" || env.URL != "postgres://test" {
		t.Fatalf("unexpected environment: %s %#v", name, env)
	}
	if env.Schema.Sources[0] != filepath.Join(dir, "schema/a.sql") {
		t.Fatalf("source was not resolved: %s", env.Schema.Sources[0])
	}
}

func TestSchemaDirectoryResolvesRelativeSources(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DefaultFile)
	if err := os.WriteFile(path, []byte(`version: 1
environments:
  local:
    schema:
      dir: internal/database/schema
      sources:
        - tenant.sql
        - nested/tenant_config.sql
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	env, _, err := cfg.Environment("local")
	if err != nil {
		t.Fatal(err)
	}
	wantDir := filepath.Join(dir, "internal/database/schema")
	if env.Schema.Dir != wantDir {
		t.Fatalf("dir = %q, want %q", env.Schema.Dir, wantDir)
	}
	if got, want := env.Schema.Sources[0], filepath.Join(wantDir, "tenant.sql"); got != want {
		t.Fatalf("source = %q, want %q", got, want)
	}
	if got, want := env.Schema.Sources[1], filepath.Join(wantDir, "nested/tenant_config.sql"); got != want {
		t.Fatalf("source = %q, want %q", got, want)
	}
}

func TestCloneConfiguration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DefaultFile)
	if err := os.WriteFile(path, []byte(`version: 1
environments:
  remote:
    url: ${SCHEMY_REMOTE_URL}
  local:
    url: ${SCHEMY_LOCAL_URL}
clones:
  development:
    from: remote
    to: local
    mode: append
    tables:
      all: true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCHEMY_REMOTE_URL", "postgres://remote")
	t.Setenv("SCHEMY_LOCAL_URL", "postgres://local")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	clone, source, target, err := cfg.Clone("development")
	if err != nil {
		t.Fatal(err)
	}
	if clone.Mode != "append" || !clone.Tables.All {
		t.Fatalf("unexpected clone: %#v", clone)
	}
	if source.URL != "postgres://remote" || target.URL != "postgres://local" {
		t.Fatalf("unexpected URLs: %s -> %s", source.URL, target.URL)
	}
}
