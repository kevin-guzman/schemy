package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kevin-guzman/schemy/internal/config"
)

func TestCloneSetupWritesAllTablesProfile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "schemy.yaml")
	contents := `version: 1
environments:
  local:
    url: postgres://local
  remote:
    url: postgres://remote
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd := newCommand(&output)
	cmd.SetArgs([]string{"--config", path, "clone", "setup", "development"})
	// Sorted environments: local=1, remote=2. Select remote, then local, then replace.
	cmd.SetIn(strings.NewReader("2\n1\n1\n"))
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	profile, source, target, err := cfg.Clone("development")
	if err != nil {
		t.Fatal(err)
	}
	if profile.From != "remote" || profile.To != "local" || profile.Mode != "replace" || !profile.Tables.All {
		t.Fatalf("unexpected profile: %#v", profile)
	}
	if source.URL != "postgres://remote" || target.URL != "postgres://local" {
		t.Fatalf("unexpected environments: source=%#v target=%#v", source, target)
	}
}
