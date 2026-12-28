package docgen

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildDocModelAndRenderHTML(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "schema", "errantfile.schema.json")
	typesPath := filepath.Join("..", "..", "internal", "config", "types.go")

	schemaBytes, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("reading schema: %v", err)
	}

	goComments, err := ExtractGoFieldComments(typesPath)
	if err != nil {
		t.Fatalf("extracting Go comments: %v", err)
	}

	if len(goComments) == 0 {
		t.Fatal("expected non-empty Go field comments from types.go")
	}

	model, err := BuildDocModel(schemaBytes, goComments)
	if err != nil {
		t.Fatalf("BuildDocModel failed: %v", err)
	}

	if len(model.Sections) == 0 || len(model.Definitions) == 0 {
		t.Fatalf("expected sections and definitions, got %d / %d", len(model.Sections), len(model.Definitions))
	}

	var buf bytes.Buffer
	if err := RenderHTML(model, &buf); err != nil {
		t.Fatalf("RenderHTML failed: %v", err)
	}

	html := buf.String()
	for _, want := range []string{
		"Errantfile Configuration Reference",
		"defaults.snapshot_mode",
		"disk-live",
		"def-imageBuildConfig",
		"def-networkConfig",
		`id="search"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("expected %q in rendered HTML output", want)
		}
	}
}

func TestGenerateHTMLFile(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "schema", "errantfile.schema.json")
	typesPath := filepath.Join("..", "..", "internal", "config", "types.go")
	outPath := filepath.Join(t.TempDir(), "errantfile-reference.html")

	if err := GenerateHTMLFile(schemaPath, typesPath, outPath); err != nil {
		t.Fatalf("GenerateHTMLFile failed: %v", err)
	}

	info, err := os.Stat(outPath)
	if err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty HTML file at %s (err=%v)", outPath, err)
	}
}
