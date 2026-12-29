// Package docgen generates browsable HTML reference documentation from Errant's JSON Schema.
package docgen

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"html/template"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

//go:embed template.html
var htmlTemplate string

// DocModel is the root view model passed to the HTML template.
type DocModel struct {
	Title       string
	Description string
	SchemaID    string
	Sections    []FieldDoc
	Definitions []DefDoc
}

// DefDoc documents a reusable $defs entry in the JSON Schema.
type DefDoc struct {
	Name        string
	Description string
	Fields      []FieldDoc
}

// FieldDoc documents a single configuration field or nested object.
type FieldDoc struct {
	Name        string
	Path        string
	Type        string
	RefAnchor   string
	Required    bool
	Default     string
	Enum        []string
	Pattern     string
	Format      string
	HasMinimum  bool
	Minimum     int
	HasMinItems bool
	MinItems    int
	Description string
	Children    []FieldDoc
}

type rawSchema struct {
	Schema               string               `json:"$schema"`
	ID                   string               `json:"$id"`
	Title                string               `json:"title"`
	Description          string               `json:"description"`
	Type                 string               `json:"type"`
	Required             []string             `json:"required"`
	Properties           map[string]rawSchema `json:"properties"`
	AdditionalProperties json.RawMessage      `json:"additionalProperties"`
	Items                *rawSchema           `json:"items"`
	Ref                  string               `json:"$ref"`
	Default              any                  `json:"default"`
	Enum                 []any                `json:"enum"`
	Pattern              string               `json:"pattern"`
	Format               string               `json:"format"`
	Minimum              *int                 `json:"minimum"`
	MinItems             *int                 `json:"minItems"`
	Defs                 map[string]rawSchema `json:"$defs"`
}

// GenerateHTMLFile reads schemaPath (and optional typesPath for Go doc enrichment)
// and writes the rendered HTML reference to outPath.
func GenerateHTMLFile(schemaPath, typesPath, outPath string) error {
	schemaBytes, err := os.ReadFile(schemaPath)
	if err != nil {
		return fmt.Errorf("reading schema %s: %w", schemaPath, err)
	}

	var goComments map[string]string
	if typesPath != "" {
		goComments, err = ExtractGoFieldComments(typesPath)
		if err != nil {
			return fmt.Errorf("extracting Go comments from %s: %w", typesPath, err)
		}
	}

	model, err := BuildDocModel(schemaBytes, goComments)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("creating output dir for %s: %w", outPath, err)
	}

	f, err := os.Create(outPath)
	if err != nil {
		return fmt.Errorf("creating output file %s: %w", outPath, err)
	}

	if err := RenderHTML(model, f); err != nil {
		_ = f.Close()

		return err
	}

	return f.Close()
}

// BuildDocModel parses raw JSON Schema bytes into a sorted DocModel.
func BuildDocModel(schemaBytes []byte, goComments map[string]string) (*DocModel, error) {
	var root rawSchema
	if err := json.Unmarshal(schemaBytes, &root); err != nil {
		return nil, fmt.Errorf("parsing JSON schema: %w", err)
	}

	reqSet := make(map[string]bool, len(root.Required))
	for _, r := range root.Required {
		reqSet[r] = true
	}

	topOrder := orderedKeys(root.Properties, []string{
		"version", "project", "defaults", "network", "networks",
		"images", "profiles", "topologies", "global_provision", "steps",
	})

	sections := make([]FieldDoc, 0, len(topOrder))
	for _, name := range topOrder {
		sections = append(sections, buildFieldDoc("", name, name, root.Properties[name], reqSet[name], goComments))
	}

	defNames := orderedKeys(root.Defs, nil)
	defs := make([]DefDoc, 0, len(defNames))

	for _, name := range defNames {
		defSchema := root.Defs[name]
		defReq := toSet(defSchema.Required)
		propNames := orderedKeys(defSchema.Properties, nil)

		fields := make([]FieldDoc, 0, len(propNames))
		for _, pName := range propNames {
			fields = append(
				fields,
				buildFieldDoc(name, pName, name+"."+pName, defSchema.Properties[pName], defReq[pName], goComments),
			)
		}

		defs = append(defs, DefDoc{
			Name:        name,
			Description: defSchema.Description,
			Fields:      fields,
		})
	}

	title := root.Title
	if title == "" {
		title = "Errantfile"
	}

	return &DocModel{
		Title:       title,
		Description: root.Description,
		SchemaID:    root.ID,
		Sections:    sections,
		Definitions: defs,
	}, nil
}

// RenderHTML renders model to w using the embedded HTML template.
func RenderHTML(model *DocModel, w io.Writer) error {
	tmpl, err := template.New("reference").Parse(htmlTemplate)
	if err != nil {
		return fmt.Errorf("parsing HTML template: %w", err)
	}

	if err := tmpl.Execute(w, model); err != nil {
		return fmt.Errorf("executing HTML template: %w", err)
	}

	return nil
}

// ExtractGoFieldComments parses a Go source file and returns doc comments keyed by YAML tag name.
func ExtractGoFieldComments(path string) (map[string]string, error) {
	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parsing Go file %s: %w", path, err)
	}

	comments := make(map[string]string)

	for _, decl := range file.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}

		for _, spec := range genDecl.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}

			structType, ok := typeSpec.Type.(*ast.StructType)
			if !ok {
				continue
			}

			collectStructFieldComments(typeSpec.Name.Name, structType, comments)
		}
	}

	return comments, nil
}

func collectStructFieldComments(typeName string, st *ast.StructType, out map[string]string) {
	for _, field := range st.Fields.List {
		yamlName := extractYAMLTagName(field.Tag)
		if yamlName == "" || yamlName == "-" {
			continue
		}

		var parts []string
		if field.Doc != nil {
			parts = append(parts, strings.TrimSpace(field.Doc.Text()))
		}

		if field.Comment != nil {
			parts = append(parts, strings.TrimSpace(field.Comment.Text()))
		}

		text := strings.TrimSpace(strings.Join(parts, " "))
		if text != "" {
			key := typeName + "." + yamlName
			if _, exists := out[key]; !exists {
				out[key] = text
			}
		}
	}
}

func extractYAMLTagName(tagLit *ast.BasicLit) string {
	if tagLit == nil {
		return ""
	}

	raw := strings.Trim(tagLit.Value, "`")
	for part := range strings.SplitSeq(raw, " ") {
		if val, ok := strings.CutPrefix(part, `yaml:"`); ok {
			val = strings.TrimSuffix(val, `"`)
			name, _, _ := strings.Cut(val, ",")

			return name
		}
	}

	return ""
}

func lookupGoComment(goComments map[string]string, defName, fieldName string) string {
	if goComments == nil {
		return ""
	}

	if defName == "" {
		return goComments["Config."+fieldName]
	}

	title := strings.ToUpper(defName[:1]) + defName[1:]
	for _, candidate := range []string{defName, title, title + "Config"} {
		if c, ok := goComments[candidate+"."+fieldName]; ok {
			return c
		}
	}

	return ""
}

func buildFieldDoc(
	defName, name, path string,
	s rawSchema,
	required bool,
	goComments map[string]string,
) FieldDoc {
	typeStr, refAnchor := resolveTypeAndRef(s)

	desc := s.Description
	if desc == "" {
		desc = lookupGoComment(goComments, defName, name)
	}

	fd := FieldDoc{
		Name:        name,
		Path:        path,
		Type:        typeStr,
		RefAnchor:   refAnchor,
		Required:    required,
		Description: desc,
		Pattern:     s.Pattern,
		Format:      s.Format,
	}

	if s.Default != nil {
		fd.Default = fmt.Sprintf("%v", s.Default)
	}

	for _, e := range s.Enum {
		fd.Enum = append(fd.Enum, fmt.Sprintf("%v", e))
	}

	if s.Minimum != nil {
		fd.HasMinimum = true
		fd.Minimum = *s.Minimum
	}

	if s.MinItems != nil {
		fd.HasMinItems = true
		fd.MinItems = *s.MinItems
	}

	if len(s.Properties) > 0 {
		childReq := toSet(s.Required)
		for _, cName := range orderedKeys(s.Properties, nil) {
			fd.Children = append(
				fd.Children,
				buildFieldDoc(name, cName, path+"."+cName, s.Properties[cName], childReq[cName], goComments),
			)
		}
	}

	return fd
}

func resolveTypeAndRef(s rawSchema) (typeStr, refAnchor string) {
	if s.Ref != "" {
		if defName, ok := strings.CutPrefix(s.Ref, "#/$defs/"); ok {
			return defName, "def-" + defName
		}

		return s.Ref, ""
	}

	if s.Type == "array" && s.Items != nil {
		itemType, itemRef := resolveTypeAndRef(*s.Items)

		return "array<" + itemType + ">", itemRef
	}

	if s.Type == "object" && len(s.AdditionalProperties) > 0 {
		var ap rawSchema
		if json.Unmarshal(s.AdditionalProperties, &ap) == nil && (ap.Ref != "" || ap.Type != "") {
			valType, valRef := resolveTypeAndRef(ap)

			return "map<string, " + valType + ">", valRef
		}
	}

	if s.Type == "" {
		return "any", ""
	}

	return s.Type, ""
}

func orderedKeys(m map[string]rawSchema, preferred []string) []string {
	seen := make(map[string]bool, len(preferred))
	out := make([]string, 0, len(m))

	for _, k := range preferred {
		if _, ok := m[k]; ok {
			out = append(out, k)
			seen[k] = true
		}
	}

	var rest []string

	for k := range m {
		if !seen[k] {
			rest = append(rest, k)
		}
	}

	slices.Sort(rest)

	return append(out, rest...)
}

func toSet(items []string) map[string]bool {
	s := make(map[string]bool, len(items))
	for _, it := range items {
		s[it] = true
	}

	return s
}
