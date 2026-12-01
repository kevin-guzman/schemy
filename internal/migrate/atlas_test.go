package migrate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteAndValidateAtlasSum(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "20260101000000_init.sql")
	if err := os.WriteFile(path, []byte("CREATE TABLE t (id int);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteAtlasSum(dir); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAtlasSum(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("SELECT 1;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAtlasSum(dir); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
}
