package migrate

import (
	"regexp"
	"testing"
)

func TestGeneratedStatementMarker(t *testing.T) {
	body := "-- Statement 1\nSET statement_timeout = 3;\nSELECT 1;\n\n-- Statement 2\nSELECT 2;\n"
	parts := generatedStatementMarker.Split(body, -1)
	if len(parts) != 3 {
		t.Fatalf("expected 3 parts, got %d: %#v", len(parts), parts)
	}
	if !regexp.MustCompile(`SELECT 2`).MatchString(parts[2]) {
		t.Fatalf("unexpected last part: %q", parts[2])
	}
}
