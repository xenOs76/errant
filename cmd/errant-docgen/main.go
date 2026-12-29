// Command errant-docgen generates docs/errantfile-reference.html from schema/errantfile.schema.json.
// errant-docgen generates the standalone HTML Errantfile reference documentation.
package main

//go:generate go -C ../.. run ./cmd/errant-docgen

import (
	"fmt"
	"os"

	"github.com/xenos76/errant/internal/docgen"
)

func main() {
	const (
		schemaPath = "schema/errantfile.schema.json"
		typesPath  = "internal/config/types.go"
		outPath    = "docs/errantfile-reference.html"
	)

	if err := docgen.GenerateHTMLFile(schemaPath, typesPath, outPath); err != nil {
		fmt.Fprintf(os.Stderr, "errant-docgen: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Generated %s from %s\n", outPath, schemaPath)
}
