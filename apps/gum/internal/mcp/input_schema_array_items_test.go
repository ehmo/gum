package mcp

import (
	"encoding/json"
	"fmt"
	"testing"
)

// TestEveryRegisteredToolInputArrayHasTypedItems guards Gemini compatibility.
//
// Gemini's function-declaration schema is an OpenAPI subset: for `type: array`
// it requires `items`, and every `items` schema needs its own `type`. A nested
// array declared as {"type":"array","items":{"type":"array"}} leaves the inner
// items undefined, and Gemini rejects the whole request with
//
//	INVALID_ARGUMENT: ...parameters.properties[...].items.items: missing field.
//
// The test walks the inputSchema of every tool on the live tools/list roster,
// including the skills helpers, so a new or edited schema cannot reintroduce
// the shape.
func TestEveryRegisteredToolInputArrayHasTypedItems(t *testing.T) {
	tools := rawToolsList(t)
	if len(tools) == 0 {
		t.Fatal("tools/list returned no tools")
	}

	for _, tool := range tools {
		var name string
		if err := json.Unmarshal(tool["name"], &name); err != nil {
			t.Fatalf("decode tool name: %v", err)
		}
		raw, ok := tool["inputSchema"]
		if !ok {
			t.Errorf("%s: registered without an inputSchema", name)
			continue
		}
		var schema any
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Errorf("%s: inputSchema is not valid JSON: %v", name, err)
			continue
		}
		walkInputSchemaArrays(t, name, "", schema)
	}
}

// TestSheetsWriteSchemaAcceptsEveryCellKind pins the validator contract the
// union exists for: a cell may be text, a number, a boolean or null, and no
// other JSON value. null is meaningful to Sheets ("skip this cell"), so a
// schema that narrows cells to strings silently changes a working call.
func TestSheetsWriteSchemaAcceptsEveryCellKind(t *testing.T) {
	resolved, err := resolveInputSchema(convenienceToolSchema("sheets_write"))
	if err != nil {
		t.Fatalf("resolve sheets_write schema: %v", err)
	}

	accepted := `{"spreadsheetId":"s","range":"Sheet1!A1:D1","values":[["text",42,true,null]],"valueInputOption":"RAW"}`
	if err := validateToolArgs(resolved, json.RawMessage(accepted)); err != nil {
		t.Errorf("mixed string/number/boolean/null cells were rejected: %v", err)
	}

	rejected := `{"spreadsheetId":"s","range":"Sheet1!A1","values":[[{"not":"a cell"}]]}`
	if err := validateToolArgs(resolved, json.RawMessage(rejected)); err == nil {
		t.Error("an object cell was accepted; the cell union must cover scalars only")
	}
}

// TestSheetsWriteSchemaAcceptsIncludeValuesInResponse pins the optional flag an
// earlier budget trim removed. The schema sets additionalProperties:false, so a
// missing declaration turns every caller that passes the documented Sheets
// option into INVALID_ARGS. The declared boolean type is asserted alongside
// acceptance: a bare {} property would accept the flag but also nonsense.
func TestSheetsWriteSchemaAcceptsIncludeValuesInResponse(t *testing.T) {
	raw := convenienceToolSchema("sheets_write")
	resolved, err := resolveInputSchema(raw)
	if err != nil {
		t.Fatalf("resolve sheets_write schema: %v", err)
	}

	for _, flag := range []string{"true", "false"} {
		args := `{"spreadsheetId":"s","range":"Sheet1!A1","values":[["x"]],"includeValuesInResponse":` + flag + `}`
		if err := validateToolArgs(resolved, json.RawMessage(args)); err != nil {
			t.Errorf("includeValuesInResponse:%s was rejected: %v", flag, err)
		}
	}

	nonBoolean := `{"spreadsheetId":"s","range":"Sheet1!A1","values":[["x"]],"includeValuesInResponse":"true"}`
	if err := validateToolArgs(resolved, json.RawMessage(nonBoolean)); err == nil {
		t.Error(`includeValuesInResponse:"true" was accepted; want a boolean-typed property`)
	}

	var schema struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("decode sheets_write schema: %v", err)
	}
	if got := schema.Properties["includeValuesInResponse"].Type; got != "boolean" {
		t.Errorf(`includeValuesInResponse.type = %q; want "boolean"`, got)
	}
}

// walkInputSchemaArrays reports every array schema under node that is missing
// items, or whose items schema is untyped. path is a JSON-pointer-like location
// used only in failure messages.
func walkInputSchemaArrays(t *testing.T, tool, path string, node any) {
	t.Helper()

	obj, ok := node.(map[string]any)
	if !ok {
		return
	}

	if schemaDeclaresType(obj, "array") {
		items, hasItems := obj["items"]
		switch {
		case !hasItems:
			t.Errorf("%s: %s declares type array without items; Gemini requires items (server rejects the request with \"items.items: missing field\")", tool, schemaPath(path))
		default:
			if !itemsSchemaIsTyped(items) {
				t.Errorf("%s: %s.items = %v; want a schema object with a type, or an anyOf/oneOf whose every branch has a type", tool, schemaPath(path), items)
			}
		}
	}

	// Name-to-schema maps.
	for _, key := range []string{"properties", "$defs", "definitions", "patternProperties"} {
		children, ok := obj[key].(map[string]any)
		if !ok {
			continue
		}
		for name, child := range children {
			walkInputSchemaArrays(t, tool, path+"/"+key+"/"+name, child)
		}
	}

	// Single-schema keywords.
	if items, ok := obj["items"]; ok {
		walkInputSchemaArrays(t, tool, path+"/items", items)
	}
	for _, key := range []string{"not", "contains", "propertyNames", "additionalProperties", "unevaluatedProperties"} {
		child, ok := obj[key]
		if !ok {
			continue
		}
		if _, isBool := child.(bool); isBool {
			continue
		}
		walkInputSchemaArrays(t, tool, path+"/"+key, child)
	}

	// Arrays of schemas.
	for _, key := range []string{"allOf", "anyOf", "oneOf", "prefixItems"} {
		children, ok := obj[key].([]any)
		if !ok {
			continue
		}
		for i, child := range children {
			walkInputSchemaArrays(t, tool, fmt.Sprintf("%s/%s/%d", path, key, i), child)
		}
	}
}

// itemsSchemaIsTyped reports whether an items schema declares a type directly,
// or is an anyOf/oneOf union whose every branch declares one. Gemini accepts
// anyOf and a "null" type, so a union of typed branches is a typed items schema.
func itemsSchemaIsTyped(items any) bool {
	obj, ok := items.(map[string]any)
	if !ok {
		return false
	}
	if typ, ok := obj["type"].(string); ok && typ != "" {
		return true
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		branches, ok := obj[key].([]any)
		if !ok || len(branches) == 0 {
			continue
		}
		allTyped := true
		for _, branch := range branches {
			branchObj, ok := branch.(map[string]any)
			if !ok {
				allTyped = false
				break
			}
			if typ, ok := branchObj["type"].(string); !ok || typ == "" {
				allTyped = false
				break
			}
		}
		if allTyped {
			return true
		}
	}
	return false
}

// schemaDeclaresType reports whether a schema object declares want as a type,
// accepting both the ordinary string form and the JSON Schema type-array form.
func schemaDeclaresType(obj map[string]any, want string) bool {
	switch typ := obj["type"].(type) {
	case string:
		return typ == want
	case []any:
		for _, v := range typ {
			if s, ok := v.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

func schemaPath(path string) string {
	if path == "" {
		return "/"
	}
	return path
}
