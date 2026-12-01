package cli

import (
	"bytes"
	"testing"
)

func TestVersionCommand(t *testing.T) {
	var output bytes.Buffer
	command := newCommand(&output)
	command.SetArgs([]string{"version"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), "schemy dev\n"; got != want {
		t.Fatalf("version output = %q, want %q", got, want)
	}
}

func TestVersionFlag(t *testing.T) {
	var output bytes.Buffer
	command := newCommand(&output)
	command.SetArgs([]string{"--version"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), "schemy dev\n"; got != want {
		t.Fatalf("--version output = %q, want %q", got, want)
	}
}
