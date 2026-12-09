package antigravity

import (
	"encoding/json"
	"testing"
)

// Gemini Schema proto takes one schema where JSON Schema allows a list; a list
// reaching Google is refused outright, so the folder must resolve every shape
// to exactly one schema.
func TestToGeminiSchemaFoldsListSchemas(t *testing.T) {
	cases := []struct {
		name   string
		schema map[string]any
		want   string
	}{
		{
			name:   "empty tuple items becomes untyped",
			schema: map[string]any{"type": "array", "items": []any{}},
			want:   `{"items":{},"type":"ARRAY"}`,
		},
		{
			name:   "single tuple item unwraps",
			schema: map[string]any{"type": "array", "items": []any{map[string]any{"type": "string"}}},
			want:   `{"items":{"type":"STRING"},"type":"ARRAY"}`,
		},
		{
			name: "tuple items become one union",
			schema: map[string]any{"type": "array", "items": []any{
				map[string]any{"type": "string"},
				map[string]any{"type": "integer"},
			}},
			want: `{"items":{"anyOf":[{"type":"STRING"},{"type":"INTEGER"}]},"type":"ARRAY"}`,
		},
		{
			name: "property written as a list becomes one schema",
			schema: map[string]any{"type": "object", "properties": map[string]any{
				"mode": []any{map[string]any{"type": "string"}, map[string]any{"type": "boolean"}},
				"path": []any{map[string]any{"type": "string"}},
			}},
			want: `{"properties":{"mode":{"anyOf":[{"type":"STRING"},{"type":"BOOLEAN"}]},"path":{"type":"STRING"}},"type":"OBJECT"}`,
		},
		{
			name:   "boolean items schema becomes untyped",
			schema: map[string]any{"type": "array", "items": false},
			want:   `{"items":{},"type":"ARRAY"}`,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got, errMarshal := json.Marshal(toGeminiSchema(tc.schema))
			if errMarshal != nil {
				t.Fatalf("marshal: %v", errMarshal)
			}
			if string(got) != tc.want {
				t.Fatalf("toGeminiSchema() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestToGeminiSchemaFoldsNestedListSchemas(t *testing.T) {
	// A list inside a list must still resolve to one schema.
	schema := map[string]any{"type": "array", "items": []any{[]any{map[string]any{"type": "string"}}}}
	got, errMarshal := json.Marshal(toGeminiSchema(schema))
	if errMarshal != nil {
		t.Fatalf("marshal: %v", errMarshal)
	}
	if want := `{"items":{"type":"STRING"},"type":"ARRAY"}`; string(got) != want {
		t.Fatalf("toGeminiSchema() = %s, want %s", got, want)
	}
}

func TestToGeminiSchemaFoldsUnionElements(t *testing.T) {
	// Elements of anyOf/oneOf/allOf must each resolve to one schema:
	// nested lists and booleans must not survive as raw JSON Schema values.
	cases := []struct {
		name   string
		schema map[string]any
		want   string
	}{
		{
			name:   "union with a nested list element",
			schema: map[string]any{"anyOf": []any{[]any{map[string]any{"type": "string"}, map[string]any{"type": "boolean"}}, map[string]any{"type": "null"}}},
			want:   `{"anyOf":[{"anyOf":[{"type":"STRING"},{"type":"BOOLEAN"}]},{"type":"NULL"}]}`,
		},
		{
			name:   "union with a boolean element",
			schema: map[string]any{"anyOf": []any{true, map[string]any{"type": "string"}}},
			want:   `{"anyOf":[{},{"type":"STRING"}]}`,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got, errMarshal := json.Marshal(toGeminiSchema(tc.schema))
			if errMarshal != nil {
				t.Fatalf("marshal: %v", errMarshal)
			}
			if string(got) != tc.want {
				t.Fatalf("toGeminiSchema() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestToGeminiSchemaFoldsNestedListInUnionItems(t *testing.T) {
	// items: [[{a},{b}], {c}] must not leave a raw list inside anyOf.
	schema := map[string]any{"type": "array", "items": []any{[]any{map[string]any{"type": "string"}, map[string]any{"type": "boolean"}}, map[string]any{"type": "null"}}}
	got, errMarshal := json.Marshal(toGeminiSchema(schema))
	if errMarshal != nil {
		t.Fatalf("marshal: %v", errMarshal)
	}
	if want := `{"items":{"anyOf":[{"anyOf":[{"type":"STRING"},{"type":"BOOLEAN"}]},{"type":"NULL"}]},"type":"ARRAY"}`; string(got) != want {
		t.Fatalf("toGeminiSchema() = %s, want %s", got, want)
	}
}
