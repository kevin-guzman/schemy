package main

import (
	"fmt"
	"os"

	"github.com/kevin-guzman/schemy/internal/migrate"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: go run ./test/integration/update_sum.go <migration-dir>")
		os.Exit(2)
	}
	if err := migrate.WriteAtlasSum(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
