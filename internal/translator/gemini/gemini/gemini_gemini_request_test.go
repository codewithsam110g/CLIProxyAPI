package gemini

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const largeInlineDataSize = 20 << 20

var largeInlineDataBenchmarkOutput []byte

func TestConvertGeminiRequestToGeminiReusesLargeNormalizedPayload(t *testing.T) {
	input := largeInlineDataGeminiRequest(true)

	// Assert the reuse invariant with t.Fatal rather than inside testing.Benchmark:
	// a failing benchmark aborts before any iteration completes and yields a zero
	// BenchmarkResult, so AllocedBytesPerOp would report 0 and silently satisfy the
	// allocation check below exactly when the payload is being copied.
	output, _ := ConvertGeminiRequestToGemini("gemini-test", input, false)
	if &output[0] != &input[0] {
		t.Fatal("normalized request should reuse the input payload")
	}
	largeInlineDataBenchmarkOutput = output

	result := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			largeInlineDataBenchmarkOutput, _ = ConvertGeminiRequestToGemini("gemini-test", input, false)
		}
	})

	if result.N == 0 {
		t.Fatal("allocation benchmark did not complete an iteration")
	}
	if allocated := result.AllocedBytesPerOp(); allocated >= 1<<20 {
		t.Fatalf("normalized 20 MiB inlineData request allocated %d bytes/op, want less than 1 MiB", allocated)
	}
}

func BenchmarkConvertGeminiRequestToGeminiLargeInlineData(b *testing.B) {
	for _, test := range []struct {
		name                  string
		includeSafetySettings bool
	}{
		{name: "normalized_passthrough", includeSafetySettings: true},
		{name: "attach_default_safety", includeSafetySettings: false},
	} {
		b.Run(test.name, func(b *testing.B) {
			input := largeInlineDataGeminiRequest(test.includeSafetySettings)
			b.ReportAllocs()
			b.SetBytes(int64(len(input)))
			b.ResetTimer()
			for b.Loop() {
				largeInlineDataBenchmarkOutput, _ = ConvertGeminiRequestToGemini("gemini-test", input, false)
			}
		})
	}
}

func largeInlineDataGeminiRequest(includeSafetySettings bool) []byte {
	prefix := `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"video/mp4","data":"`
	suffix := `"}}]}]`
	if includeSafetySettings {
		suffix += `,"safetySettings":[]`
	}
	return []byte(prefix + strings.Repeat("A", largeInlineDataSize) + suffix + `}`)
}

func TestBackfillEmptyFunctionResponseNames_Single(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"output": "file1.txt"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected backfilled name 'Bash', got '%s'", name)
	}
}

func TestBackfillEmptyFunctionResponseNames_Parallel(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Read", "args": {"path": "/a"}}},
					{"functionCall": {"name": "Grep", "args": {"pattern": "x"}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "content a"}}},
					{"functionResponse": {"name": "", "response": {"result": "match x"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name0 := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	name1 := gjson.GetBytes(out, "contents.1.parts.1.functionResponse.name").String()
	if name0 != "Read" {
		t.Errorf("Expected first name 'Read', got '%s'", name0)
	}
	if name1 != "Grep" {
		t.Errorf("Expected second name 'Grep', got '%s'", name1)
	}
}

func TestBackfillEmptyFunctionResponseNames_PreservesExisting(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "Bash", "response": {"result": "ok"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected preserved name 'Bash', got '%s'", name)
	}
}

func TestConvertGeminiRequestToGemini_BackfillsEmptyName(t *testing.T) {
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {"cmd": "ls"}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"output": "file1.txt"}}}
				]
			}
		]
	}`)

	out, _ := ConvertGeminiRequestToGemini("", input, false)

	name := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	if name != "Bash" {
		t.Errorf("Expected backfilled name 'Bash', got '%s'", name)
	}
}

func TestBackfillEmptyFunctionResponseNames_MoreResponsesThanCalls(t *testing.T) {
	// Extra responses beyond the call count should not panic and should be left unchanged.
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Bash", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "ok"}}},
					{"functionResponse": {"name": "", "response": {"result": "extra"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name0 := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	if name0 != "Bash" {
		t.Errorf("Expected first name 'Bash', got '%s'", name0)
	}
	// Second response has no matching call, should remain empty
	name1 := gjson.GetBytes(out, "contents.1.parts.1.functionResponse.name").String()
	if name1 != "" {
		t.Errorf("Expected second name to remain empty, got '%s'", name1)
	}
}

func TestBackfillEmptyFunctionResponseNames_MultipleGroups(t *testing.T) {
	// Two sequential call/response groups should each get correct names.
	input := []byte(`{
		"contents": [
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Read", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "content"}}}
				]
			},
			{
				"role": "model",
				"parts": [
					{"functionCall": {"name": "Grep", "args": {}}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"name": "", "response": {"result": "match"}}}
				]
			}
		]
	}`)

	out := backfillEmptyFunctionResponseNames(input)

	name0 := gjson.GetBytes(out, "contents.1.parts.0.functionResponse.name").String()
	name1 := gjson.GetBytes(out, "contents.3.parts.0.functionResponse.name").String()
	if name0 != "Read" {
		t.Errorf("Expected first group name 'Read', got '%s'", name0)
	}
	if name1 != "Grep" {
		t.Errorf("Expected second group name 'Grep', got '%s'", name1)
	}
}

func TestConvertGeminiRequestToGemini_FunctionResponseWithInvalidRoleNormalizesToUser(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "reminder"}]},
			{"role": "invalid", "parts": [{"functionResponse": {"name": "lookup", "response": {}}}]}
		]
	}`)
	out, _ := ConvertGeminiRequestToGemini("gemini-3-flash", inputJSON, false)
	contents := gjson.GetBytes(out, "contents").Array()
	if len(contents) != 2 {
		t.Fatalf("expected 2 contents, got %d", len(contents))
	}
	if got := contents[1].Get("role").String(); got != "user" {
		t.Fatalf("functionResponse invalid role should normalize to user, got %q", got)
	}
}

func TestConvertGeminiRequestToGemini_NormalizesParametersNumericConstraints_Issue7149(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "run command"}]}
		],
		"tools": [
			{
				"functionDeclarations": [
					{
						"name": "run_command",
						"parameters": {
							"type": "OBJECT",
							"minProperties": "1",
							"maxProperties": "10",
							"properties": {
								"Message": {
									"type": "STRING",
									"minLength": "1",
									"maxLength": "200",
									"enum": ["1", "2"],
									"default": "1",
									"example": "1",
									"examples": ["1", {"minLength": "1"}]
								},
								"Args": {
									"type": "ARRAY",
									"minItems": "1",
									"maxItems": "5",
									"items": {
										"type": "STRING",
										"minLength": "2",
										"maxLength": "50"
									}
								},
								"Filter": {
									"anyOf": [
										{"type": "STRING", "minLength": "3"},
										{"type": "ARRAY", "minItems": "4", "items": {"type": "STRING"}}
									]
								},
								"minLength": {
									"type": "STRING",
									"minLength": "6",
									"default": "6"
								},
								"properties": {
									"type": "STRING",
									"minLength": "7"
								},
								"default": {
									"type": "STRING",
									"minLength": "8",
									"default": "8"
								},
								"a\\b": {
									"type": "STRING",
									"minLength": "11"
								}
							},
							"patternProperties": {
								"^\\d+$": {
									"type": "STRING",
									"maxLength": "12"
								}
							},
							"x-metadata": {
								"minLength": "2",
								"maxItems": "9"
							},
							"schema": {
								"minLength": "10"
							}
						}
					}
				]
			}
		],
		"generationConfig": {
			"responseSchema": {
				"type": "OBJECT",
				"minProperties": "1",
				"properties": {
					"Summary": {
						"type": "STRING",
						"minLength": "5"
					}
				}
			}
		}
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-2.5-pro", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}

	if gjson.GetBytes(out, "tools.0.function_declarations").Exists() {
		t.Fatalf("expected camelCase functionDeclarations to be preserved, got: %s", out)
	}
	decl := gjson.GetBytes(out, "tools.0.functionDeclarations.0")
	if decl.Get("parameters").Exists() {
		t.Fatalf("expected parameters to be converted to parametersJsonSchema, got: %s", decl.Raw)
	}
	schema := decl.Get("parametersJsonSchema")
	if !schema.Exists() {
		t.Fatalf("expected parametersJsonSchema to exist, got: %s", decl.Raw)
	}

	numericChecks := []struct {
		path string
		want int64
	}{
		{"minProperties", 1},
		{"maxProperties", 10},
		{"properties.Message.minLength", 1},
		{"properties.Message.maxLength", 200},
		{"properties.Args.minItems", 1},
		{"properties.Args.maxItems", 5},
		{"properties.Args.items.minLength", 2},
		{"properties.Args.items.maxLength", 50},
		{"properties.Filter.anyOf.0.minLength", 3},
		{"properties.Filter.anyOf.1.minItems", 4},
		{"properties.minLength.minLength", 6},
		{"properties.properties.minLength", 7},
		{"properties.default.minLength", 8},
	}
	for _, tc := range numericChecks {
		got := schema.Get(tc.path)
		if got.Type != gjson.Number || got.Int() != tc.want {
			t.Errorf("parametersJsonSchema.%s = %v (type %v), want number %d; schema=%s", tc.path, got.Raw, got.Type, tc.want, schema.Raw)
		}
	}

	stringChecks := []struct {
		path string
		want string
	}{
		{"properties.Message.enum.0", "1"},
		{"properties.Message.enum.1", "2"},
		{"properties.Message.default", "1"},
		{"properties.Message.example", "1"},
		{"properties.Message.examples.0", "1"},
		{"properties.Message.examples.1.minLength", "1"},
		{"properties.minLength.default", "6"},
		{"properties.default.default", "8"},
		{"x-metadata.minLength", "2"},
		{"x-metadata.maxItems", "9"},
		{"schema.minLength", "10"},
	}
	for _, tc := range stringChecks {
		got := schema.Get(tc.path)
		if got.Type != gjson.String || got.String() != tc.want {
			t.Errorf("parametersJsonSchema.%s = %v (type %v), want string %q", tc.path, got.Raw, got.Type, tc.want)
		}
	}
	if got := schema.Get("properties").Map()[`a\b`].Get("minLength"); got.Type != gjson.Number || got.Int() != 11 {
		t.Errorf(`parametersJsonSchema.properties["a\\b"].minLength = %s (type %v), want number 11`, got.Raw, got.Type)
	}
	if _, bogus := schema.Get("properties").Map()["ab"]; bogus {
		t.Errorf(`unexpected fabricated property "ab" in parametersJsonSchema.properties`)
	}
	if got := schema.Get("patternProperties").Map()[`^\d+$`].Get("maxLength"); got.Type != gjson.Number || got.Int() != 12 {
		t.Errorf(`parametersJsonSchema.patternProperties["^\\d+$"].maxLength = %s (type %v), want number 12`, got.Raw, got.Type)
	}

	respSchema := gjson.GetBytes(out, "generationConfig.responseJsonSchema")
	if !respSchema.Exists() {
		t.Fatalf("expected generationConfig.responseJsonSchema to exist, got: %s", out)
	}
	if got := respSchema.Get("minProperties"); got.Type != gjson.Number || got.Int() != 1 {
		t.Errorf("responseJsonSchema.minProperties = %v (type %v), want number 1", got.Raw, got.Type)
	}
	if got := respSchema.Get("properties.Summary.minLength"); got.Type != gjson.Number || got.Int() != 5 {
		t.Errorf("responseJsonSchema.properties.Summary.minLength = %v (type %v), want number 5", got.Raw, got.Type)
	}
}

func TestConvertGeminiRequestToGemini_NormalizesNumericProtoSchemaTypes_Issue8032(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
		"tools": [{
			"functionDeclarations": [{
				"name": "search",
				"parameters": {
					"type": 6,
					"properties": {
						"query": {"type": 1},
						"tags": {"type": 5, "items": {"type": 1}},
						"limit": {"type": 3},
						"verbose": {"type": 4}
					},
					"required": ["query"]
				}
			}]
		}],
		"generationConfig": {
			"responseSchema": {
				"type": 6,
				"properties": {
					"score": {"type": 2},
					"empty": {"type": 7}
				}
			}
		}
	}`)

	out, err := ConvertGeminiRequestToGemini("gemini-3-flash", inputJSON, false)
	if err != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", err)
	}

	if gjson.GetBytes(out, "tools.0.function_declarations").Exists() {
		t.Fatalf("expected camelCase functionDeclarations to be preserved, got: %s", out)
	}
	params := gjson.GetBytes(out, "tools.0.functionDeclarations.0.parametersJsonSchema")
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.query.type", "string"},
		{"properties.tags.type", "array"},
		{"properties.tags.items.type", "string"},
		{"properties.limit.type", "integer"},
		{"properties.verbose.type", "boolean"},
	} {
		got := params.Get(tc.path)
		if got.Type != gjson.String || got.String() != tc.want {
			t.Errorf("parametersJsonSchema.%s = %s (type %v), want string %q", tc.path, got.Raw, got.Type, tc.want)
		}
	}

	respSchema := gjson.GetBytes(out, "generationConfig.responseJsonSchema")
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.score.type", "number"},
		{"properties.empty.type", "null"},
	} {
		got := respSchema.Get(tc.path)
		if got.Type != gjson.String || got.String() != tc.want {
			t.Errorf("responseJsonSchema.%s = %s (type %v), want string %q", tc.path, got.Raw, got.Type, tc.want)
		}
	}
}

func TestConvertGeminiRequestToGemini_PreservesFunctionDeclarationsCasing_Issue9293(t *testing.T) {
	t.Run("camelCase functionDeclarations with parameters stays camelCase and lowercases types", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "test tools"}]}],
			"tools": [
				{
					"functionDeclarations": [
						{
							"name": "send_message",
							"description": "Send a message.",
							"parameters": {
								"type": "OBJECT",
								"properties": {
									"Message": {
										"type": "STRING",
										"minLength": "1"
									}
								},
								"required": ["Message"]
							}
						}
					]
				}
			]
		}`)

		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}

		if gjson.GetBytes(out, "tools.0.function_declarations").Exists() {
			t.Fatalf("expected camelCase functionDeclarations to be preserved without renaming to function_declarations; out=%s", out)
		}
		decl := gjson.GetBytes(out, "tools.0.functionDeclarations.0")
		if !decl.Exists() {
			t.Fatalf("expected tools.0.functionDeclarations.0 to exist; out=%s", out)
		}
		if decl.Get("parameters").Exists() {
			t.Fatalf("expected parameters to be rewritten to parametersJsonSchema; decl=%s", decl.Raw)
		}
		schema := decl.Get("parametersJsonSchema")
		if !schema.Exists() {
			t.Fatalf("expected parametersJsonSchema to exist; decl=%s", decl.Raw)
		}
		if got := schema.Get("type").String(); got != "object" {
			t.Errorf("parametersJsonSchema.type = %q, want %q; schema=%s", got, "object", schema.Raw)
		}
		if got := schema.Get("properties.Message.type").String(); got != "string" {
			t.Errorf("parametersJsonSchema.properties.Message.type = %q, want %q; schema=%s", got, "string", schema.Raw)
		}
		if got := schema.Get("properties.Message.minLength"); got.Type != gjson.Number || got.Int() != 1 {
			t.Errorf("parametersJsonSchema.properties.Message.minLength = %s (type %v), want number 1", got.Raw, got.Type)
		}
	})

	t.Run("camelCase functionDeclarations already normalized keeps key unchanged", func(t *testing.T) {
		input := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"ping","parametersJsonSchema":{"type":"object","properties":{"q":{"type":"string"}}}}]}],"safetySettings":[]}`)
		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}
		if gjson.GetBytes(out, "tools.0.function_declarations").Exists() {
			t.Fatalf("unexpected function_declarations key created; out=%s", out)
		}
		if !gjson.GetBytes(out, "tools.0.functionDeclarations.0.parametersJsonSchema").Exists() {
			t.Fatalf("expected tools.0.functionDeclarations.0.parametersJsonSchema to remain; out=%s", out)
		}
		if &out[0] != &input[0] {
			t.Fatalf("already-normalized camelCase functionDeclarations payload should reuse input buffer")
		}
	})

	t.Run("snake_case function_declarations stays snake_case and uses parameters_json_schema", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "test tools"}]}],
			"tools": [
				{
					"function_declarations": [
						{
							"name": "send_message",
							"parameters": {
								"type": "OBJECT",
								"properties": {
									"Message": {"type": "STRING", "minLength": "1"}
								}
							}
						},
						{
							"name": "already_json_schema",
							"parameters_json_schema": {
								"type": "OBJECT",
								"properties": {
									"Count": {"type": "INTEGER"}
								}
							}
						}
					]
				}
			]
		}`)

		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}
		if gjson.GetBytes(out, "tools.0.functionDeclarations").Exists() {
			t.Fatalf("expected snake_case function_declarations not to create functionDeclarations; out=%s", out)
		}
		decl0 := gjson.GetBytes(out, "tools.0.function_declarations.0")
		if decl0.Get("parameters").Exists() || decl0.Get("parametersJsonSchema").Exists() {
			t.Fatalf("expected snake_case declaration to rewrite parameters to parameters_json_schema; decl=%s", decl0.Raw)
		}
		schema0 := decl0.Get("parameters_json_schema")
		if schema0.Get("type").String() != "object" || schema0.Get("properties.Message.type").String() != "string" || schema0.Get("properties.Message.minLength").Int() != 1 {
			t.Fatalf("unexpected snake_case parameters_json_schema: %s", schema0.Raw)
		}
		schema1 := gjson.GetBytes(out, "tools.0.function_declarations.1.parameters_json_schema")
		if schema1.Get("type").String() != "object" || schema1.Get("properties.Count.type").String() != "integer" {
			t.Fatalf("unexpected existing parameters_json_schema normalization: %s", schema1.Raw)
		}
	})

	t.Run("camelCase functionDeclarations with existing uppercase parametersJsonSchema normalizes in place", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
			"tools": [
				{
					"functionDeclarations": [
						{
							"name": "lookup",
							"parametersJsonSchema": {
								"type": "OBJECT",
								"properties": {
									"Query": {"type": "STRING", "minLength": "2"}
								}
							}
						}
					],
					"googleSearch": {}
				}
			]
		}`)

		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}
		if gjson.GetBytes(out, "tools.0.function_declarations").Exists() {
			t.Fatalf("unexpected function_declarations key created; out=%s", out)
		}
		if !gjson.GetBytes(out, "tools.0.googleSearch").Exists() {
			t.Fatalf("expected sibling googleSearch key to remain; out=%s", out)
		}
		schema := gjson.GetBytes(out, "tools.0.functionDeclarations.0.parametersJsonSchema")
		if schema.Get("type").String() != "object" || schema.Get("properties.Query.type").String() != "string" || schema.Get("properties.Query.minLength").Int() != 2 {
			t.Fatalf("unexpected normalized parametersJsonSchema: %s", schema.Raw)
		}
	})

	t.Run("explicit null parameters preserves and normalizes existing json schema carrier", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
			"tools": [
				{
					"function_declarations": [
						{
							"name": "lookup_snake",
							"parameters": null,
							"parameters_json_schema": {
								"type": "OBJECT",
								"properties": {
									"city": {"type": "STRING"}
								}
							}
						},
						{
							"name": "lookup_snake_alt",
							"parameters": null,
							"parametersJsonSchema": {
								"type": "OBJECT",
								"properties": {
									"city": {"type": "STRING"}
								}
							}
						}
					]
				},
				{
					"functionDeclarations": [
						{
							"name": "lookup_camel",
							"parameters": null,
							"parametersJsonSchema": {
								"type": "OBJECT",
								"properties": {
									"city": {"type": "STRING"}
								}
							}
						}
					]
				}
			]
		}`)

		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}

		declSnake := gjson.GetBytes(out, "tools.0.function_declarations.0")
		if declSnake.Get("parameters").Exists() || declSnake.Get("parametersJsonSchema").Exists() {
			t.Fatalf("expected null parameters removed without conflicting alias: %s", declSnake.Raw)
		}
		schemaSnake := declSnake.Get("parameters_json_schema")
		if !schemaSnake.IsObject() || schemaSnake.Get("type").String() != "object" || schemaSnake.Get("properties.city.type").String() != "string" {
			t.Fatalf("expected valid snake_case parameters_json_schema preserved and normalized: %s", declSnake.Raw)
		}

		declSnakeAlt := gjson.GetBytes(out, "tools.0.function_declarations.1")
		if declSnakeAlt.Get("parameters").Exists() || declSnakeAlt.Get("parameters_json_schema").Exists() {
			t.Fatalf("expected null parameters removed and alt schema preserved: %s", declSnakeAlt.Raw)
		}
		schemaSnakeAlt := declSnakeAlt.Get("parametersJsonSchema")
		if !schemaSnakeAlt.IsObject() || schemaSnakeAlt.Get("type").String() != "object" || schemaSnakeAlt.Get("properties.city.type").String() != "string" {
			t.Fatalf("expected valid alt parametersJsonSchema preserved and normalized: %s", declSnakeAlt.Raw)
		}

		declCamel := gjson.GetBytes(out, "tools.1.functionDeclarations.0")
		if declCamel.Get("parameters").Exists() || declCamel.Get("parameters_json_schema").Exists() {
			t.Fatalf("expected null parameters removed without conflicting alias: %s", declCamel.Raw)
		}
		schemaCamel := declCamel.Get("parametersJsonSchema")
		if !schemaCamel.IsObject() || schemaCamel.Get("type").String() != "object" || schemaCamel.Get("properties.city.type").String() != "string" {
			t.Fatalf("expected valid camelCase parametersJsonSchema preserved and normalized: %s", declCamel.Raw)
		}
	})

	t.Run("non-null parameters deletes conflicting alternate json schema alias", func(t *testing.T) {
		input := []byte(`{
			"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
			"tools": [
				{
					"function_declarations": [
						{
							"name": "snake_conflict",
							"parameters": {"type": "OBJECT", "properties": {"city": {"type": "STRING"}}},
							"parametersJsonSchema": {"type": "OBJECT", "properties": {"stale": {"type": "STRING"}}}
						}
					]
				},
				{
					"functionDeclarations": [
						{
							"name": "camel_conflict",
							"parameters": {"type": "OBJECT", "properties": {"city": {"type": "STRING"}}},
							"parameters_json_schema": {"type": "OBJECT", "properties": {"stale": {"type": "STRING"}}}
						}
					]
				}
			]
		}`)

		out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
		if errConv != nil {
			t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
		}

		declSnake := gjson.GetBytes(out, "tools.0.function_declarations.0")
		if declSnake.Get("parameters").Exists() || declSnake.Get("parametersJsonSchema").Exists() {
			t.Fatalf("expected conflicting camelCase alias deleted on snake_case declaration: %s", declSnake.Raw)
		}
		if got := declSnake.Get("parameters_json_schema.properties.city.type").String(); got != "string" {
			t.Fatalf("expected normalized parameters_json_schema from parameters: %s", declSnake.Raw)
		}

		declCamel := gjson.GetBytes(out, "tools.1.functionDeclarations.0")
		if declCamel.Get("parameters").Exists() || declCamel.Get("parameters_json_schema").Exists() {
			t.Fatalf("expected conflicting snake_case alias deleted on camelCase declaration: %s", declCamel.Raw)
		}
		if got := declCamel.Get("parametersJsonSchema.properties.city.type").String(); got != "string" {
			t.Fatalf("expected normalized parametersJsonSchema from parameters: %s", declCamel.Raw)
		}
	})
}

func TestConvertGeminiRequestToGemini_LowercasesProtobufSchemaTypes_Issue9293(t *testing.T) {
	input := []byte(`{
		"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
		"tools": [{
			"functionDeclarations": [{
				"name": "all_types",
				"parameters": {
					"type": "OBJECT",
					"properties": {
						"str": {"type": "STRING", "enum": ["OBJECT", "STRING"], "default": "OBJECT", "example": "STRING", "examples": ["ARRAY", {"type": "OBJECT"}]},
						"num": {"type": "NUMBER"},
						"int": {"type": "INTEGER"},
						"bool": {"type": "BOOLEAN"},
						"arr": {"type": "ARRAY", "items": {"type": "STRING"}},
						"nil": {"type": "NULL"},
						"type": {"type": "STRING"}
					},
					"x-metadata": {"type": "OBJECT"}
				}
			}]
		}],
		"generationConfig": {
			"responseSchema": {
				"type": "OBJECT",
				"properties": {
					"score": {"type": "NUMBER"},
					"tags": {"type": "ARRAY", "items": {"type": "STRING"}}
				}
			}
		}
	}`)

	out, errConv := ConvertGeminiRequestToGemini("gemini-4-carbon", input, false)
	if errConv != nil {
		t.Fatalf("ConvertGeminiRequestToGemini returned error: %v", errConv)
	}

	params := gjson.GetBytes(out, "tools.0.functionDeclarations.0.parametersJsonSchema")
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.str.type", "string"},
		{"properties.num.type", "number"},
		{"properties.int.type", "integer"},
		{"properties.bool.type", "boolean"},
		{"properties.arr.type", "array"},
		{"properties.arr.items.type", "string"},
		{"properties.nil.type", "null"},
		{"properties.type.type", "string"},
		{"properties.str.enum.0", "OBJECT"},
		{"properties.str.enum.1", "STRING"},
		{"properties.str.default", "OBJECT"},
		{"properties.str.example", "STRING"},
		{"properties.str.examples.0", "ARRAY"},
		{"properties.str.examples.1.type", "OBJECT"},
		{"x-metadata.type", "OBJECT"},
	} {
		got := params.Get(tc.path)
		if got.Type != gjson.String || got.String() != tc.want {
			t.Errorf("parametersJsonSchema.%s = %s (type %v), want %q; schema=%s", tc.path, got.Raw, got.Type, tc.want, params.Raw)
		}
	}

	respSchema := gjson.GetBytes(out, "generationConfig.responseJsonSchema")
	for _, tc := range []struct {
		path string
		want string
	}{
		{"type", "object"},
		{"properties.score.type", "number"},
		{"properties.tags.type", "array"},
		{"properties.tags.items.type", "string"},
	} {
		got := respSchema.Get(tc.path)
		if got.Type != gjson.String || got.String() != tc.want {
			t.Errorf("responseJsonSchema.%s = %s (type %v), want %q; schema=%s", tc.path, got.Raw, got.Type, tc.want, respSchema.Raw)
		}
	}
}
