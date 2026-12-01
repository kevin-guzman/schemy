package migrate

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
)

// WriteAtlasSum writes Atlas' cumulative checksum format, keeping generated
// migration directories directly consumable by Atlas.
func WriteAtlasSum(dir string) error {
	files, err := LoadFiles(dir)
	if err != nil {
		return err
	}
	h := sha256.New()
	type entry struct{ name, hash string }
	entries := make([]entry, 0, len(files))
	for _, file := range files {
		name := filepath.Base(file.Path)
		h.Write([]byte(name))
		h.Write([]byte(file.SQL))
		entries = append(entries, entry{name, base64.StdEncoding.EncodeToString(h.Sum(nil))})
	}
	top := sha256.New()
	for _, e := range entries {
		top.Write([]byte(e.name))
		top.Write([]byte(e.hash))
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "h1:%s\n", base64.StdEncoding.EncodeToString(top.Sum(nil)))
	for _, e := range entries {
		fmt.Fprintf(&out, "%s h1:%s\n", e.name, e.hash)
	}
	if err := os.WriteFile(filepath.Join(dir, "atlas.sum"), out.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write atlas.sum: %w", err)
	}
	return nil
}

func ValidateAtlasSum(dir string) error {
	path := filepath.Join(dir, "atlas.sum")
	want, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "schemy-atlas-sum-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	files, err := LoadFiles(dir)
	if err != nil {
		return err
	}
	for _, file := range files {
		if err := os.WriteFile(filepath.Join(tmp, filepath.Base(file.Path)), []byte(file.SQL), 0o600); err != nil {
			return err
		}
	}
	if err := WriteAtlasSum(tmp); err != nil {
		return err
	}
	got, err := os.ReadFile(filepath.Join(tmp, "atlas.sum"))
	if err != nil {
		return err
	}
	if !bytes.Equal(want, got) {
		return fmt.Errorf("atlas.sum does not match the migration directory")
	}
	return nil
}
