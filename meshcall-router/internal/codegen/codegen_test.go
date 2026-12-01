package codegen

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/t4wefan/meshcall/meshcall-router/internal/contract"
)

// update rewrites the expected files that exist from the current generators:
// go test ./internal/codegen -update. Review the diff before committing.
var update = flag.Bool("update", false, "rewrite golden files")

// testdata/<case>/ holds a contract and the exact output the original Python
// generators produced for it (single files, package modules, whole packages).
// The Go generators must reproduce every byte.
func TestGeneratorsMatchGolden(t *testing.T) {
	cases, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range cases {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join("testdata", entry.Name())
		t.Run(entry.Name(), func(t *testing.T) {
			doc, err := contract.Load(filepath.Join(dir, "contract.json"))
			if err != nil {
				t.Fatal(err)
			}
			service, err := doc.Select("")
			if err != nil {
				t.Fatal(err)
			}
			expect := func(name, got string) {
				t.Helper()
				want, err := os.ReadFile(filepath.Join(dir, name))
				if os.IsNotExist(err) {
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if *update && string(want) != got {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(got), 0o644); err != nil {
						t.Fatal(err)
					}
					return
				}
				if string(want) != got {
					t.Errorf("%s differs:\n%s", name, firstDiff(string(want), got))
				}
			}
			for _, target := range Targets() {
				expect(target.Golden, target.Render(service, TargetOptions{}))
			}
			expect("single.py", RenderPythonClient(service, PythonOptions{}))
			expect("models.py", RenderPythonModels(service))
			expect("client.py", RenderPythonClientModule(service, PythonOptions{}))
			for rel, content := range PythonPackage(service, PackageOptions{}) {
				expect(filepath.Join("py-package", rel), content)
			}
			if single, err := RenderTypeScriptClient(service, TypeScriptOptions{}); err == nil {
				expect("single.ts", single)
				models, _ := RenderTypeScriptModels(service, TypeScriptOptions{})
				expect("models.ts", models)
				client, _ := RenderTypeScriptClientModule(service, TypeScriptOptions{})
				expect("client.ts", client)
				files, _ := TypeScriptPackage(service, PackageOptions{PackageName: "meshcall-demo-client", RuntimeVersion: "file:../../meshcall-ts"})
				for rel, content := range files {
					expect(filepath.Join("ts-package", rel), content)
				}
			} else if _, statErr := os.Stat(filepath.Join(dir, "single.ts")); statErr == nil {
				t.Errorf("TypeScript generation failed: %v", err)
			}
		})
	}
}

func firstDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		var a, b string
		if i < len(w) {
			a = w[i]
		}
		if i < len(g) {
			b = g[i]
		}
		if a != b {
			return "line " + itoa(i+1) + ":\n  want: " + a + "\n  got:  " + b
		}
	}
	return "lengths differ"
}

func TestPythonLiterals(t *testing.T) {
	cases := map[string]string{
		`"it's"`: `"it's"`, `"say \"hi\""`: `'say "hi"'`, `"a\nb"`: `'a\nb'`, `"héllo"`: `'héllo'`,
		`1`: `1`, `1.0`: `1.0`, `0.1`: `0.1`, `1e-05`: `1e-05`, `1e16`: `1e+16`, `123456.0`: `123456.0`, `-2.5`: `-2.5`,
		`true`: `True`, `null`: `None`, `[1, "a", null]`: `[1, 'a', None]`, `{"b": 1, "a": [2]}`: `{'b': 1, 'a': [2]}`,
	}
	for input, want := range cases {
		value, err := contract.DecodeOrdered([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		if got := pyRepr(value); got != want {
			t.Errorf("repr(%s) = %s, want %s", input, got, want)
		}
	}
	dumps := map[string]string{
		`"héllo 😀"`: `"h\u00e9llo \ud83d\ude00"`, `{"a": [1, 2.5, true, null]}`: `{"a": [1, 2.5, true, null]}`, `"x\"y"`: `"x\"y"`,
	}
	for input, want := range dumps {
		value, _ := contract.DecodeOrdered([]byte(input))
		if got := jsonDumps(value); got != want {
			t.Errorf("dumps(%s) = %s, want %s", input, got, want)
		}
	}
}

// Every model a TypeScript client module mentions must be imported; the
// golden files would happily pin a module that does not compile.
func TestTypeScriptClientImportsEveryModelItUses(t *testing.T) {
	exported := regexp.MustCompile(`export (?:interface|type|const) (\w+)`)
	imports := regexp.MustCompile(`import (?:type )?\{([^}]*)\}`)
	identifiers := regexp.MustCompile(`\b[A-Z]\w*\b`)
	cases, _ := filepath.Glob("testdata/*/ts-package/src/client.ts")
	for _, path := range cases {
		client, _ := os.ReadFile(path)
		models, _ := os.ReadFile(filepath.Join(filepath.Dir(path), "models.ts"))
		imported := map[string]bool{}
		for _, m := range imports.FindAllStringSubmatch(string(client), -1) {
			for _, name := range strings.Split(m[1], ",") {
				imported[strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "type "))] = true
			}
		}
		modelNames := map[string]bool{}
		for _, m := range exported.FindAllStringSubmatch(string(models), -1) {
			modelNames[m[1]] = true
		}
		for _, name := range identifiers.FindAllString(string(client), -1) {
			if modelNames[name] && !imported[name] {
				t.Errorf("%s uses %s without importing it", path, name)
			}
		}
	}
}

func TestPythonClientStreamItemsClash(t *testing.T) {
	contractJSON := `{
  "protocol": "meshcall/1",
  "services": [
    {
      "name": "test.v1.Files",
      "source_qualname": "Files",
      "methods": [
        {
          "name": "upload",
          "stream": "client_stream",
          "parameters": ["items"],
          "request": {
            "qualname": "UploadRequest",
            "schema": {
              "type": "object",
              "properties": {"items": {"type": "integer"}},
              "required": ["items"]
            }
          },
          "input_item": {
            "qualname": "Chunk",
            "schema": {
              "type": "object",
              "properties": {"data": {"type": "string"}},
              "required": ["data"]
            }
          },
          "response": {
            "qualname": "UploadResult",
            "schema": {
              "type": "object",
              "properties": {"count": {"type": "integer"}},
              "required": ["count"]
            }
          }
        },
        {
          "name": "upload_both",
          "stream": "client_stream",
          "parameters": ["items", "items_value"],
          "request": {
            "qualname": "UploadBothRequest",
            "schema": {
              "type": "object",
              "properties": {
                "items": {"type": "integer"},
                "items_value": {"type": "string"}
              },
              "required": ["items", "items_value"]
            }
          },
          "input_item": {
            "qualname": "Chunk",
            "schema": {
              "type": "object",
              "properties": {"data": {"type": "string"}},
              "required": ["data"]
            }
          },
          "response": {
            "qualname": "UploadResult",
            "schema": {
              "type": "object",
              "properties": {"count": {"type": "integer"}},
              "required": ["count"]
            }
          }
        },
        {
          "name": "batch",
          "stream": "unary",
          "parameters": ["items"],
          "request": {
            "qualname": "BatchRequest",
            "schema": {
              "type": "object",
              "properties": {"items": {"type": "array", "items": {"type": "string"}}},
              "required": ["items"]
            }
          },
          "response": {
            "qualname": "UploadResult",
            "schema": {
              "type": "object",
              "properties": {"count": {"type": "integer"}},
              "required": ["count"]
            }
          }
        }
      ]
    }
  ]
}`
	path := filepath.Join(t.TempDir(), "contract.json")
	if err := os.WriteFile(path, []byte(contractJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	doc, err := contract.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	service, err := doc.Select("")
	if err != nil {
		t.Fatal(err)
	}
	got := RenderPythonClient(service, PythonOptions{})
	for _, want := range []string{
		"async def upload(\n        self,\n        items_value: int,\n        items: AsyncIterable[Chunk],\n    ) -> UploadResult:",
		"request = UploadRequest(\n            items=items_value,\n        )",
		"async def upload_both(\n        self,\n        items_value2: int,\n        items_value: str,\n        items: AsyncIterable[Chunk],\n    ) -> UploadResult:",
		"request = UploadBothRequest(\n            items=items_value2,\n            items_value=items_value,\n        )",
		"async def batch(\n        self,\n        items: list[str],\n    ) -> UploadResult:",
		"request = BatchRequest(\n            items=items,\n        )",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("generated Python missing %q\n---\n%s", want, got)
		}
	}
}

func TestPythonOptionalFieldsOmittedWhenNone(t *testing.T) {
	doc, err := contract.Load(filepath.Join("testdata", "optional-params", "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	service, err := doc.Select("")
	if err != nil {
		t.Fatal(err)
	}
	got := RenderPythonClient(service, PythonOptions{})
	for _, want := range []string{
		"    async def list(\n        self,\n        all: bool | None,\n        limit: int | None,\n        cwd: str,\n    ) -> Total:",
		"        _request_data: dict[str, object] = {\n            'cwd': cwd,\n        }",
		"        if all is not None:\n            _request_data['all'] = all",
		"        if limit is not None:\n            _request_data['limit'] = limit",
		"        request = ListRequest.model_validate(_request_data)",
		"    async def upload(\n        self,\n        path: str,\n        size: int | None,\n        overwrite: bool | None,\n        items: AsyncIterable[Chunk],\n    ) -> Total:",
		"        _request_data: dict[str, object] = {\n            'path': path,\n        }",
		"        if size is not None:\n            _request_data['size'] = size",
		"        if overwrite is not None:\n            _request_data['overwrite'] = overwrite",
		"        request = UploadRequest.model_validate(_request_data)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("optional-params Python missing %q\n---\n%s", want, got)
		}
	}

	nullableContract := `{
  "protocol": "meshcall/1",
  "services": [
    {
      "name": "test.v1.Search",
      "source_qualname": "Search",
      "methods": [
        {
          "name": "query",
          "stream": "unary",
          "parameters": ["cursor", "note"],
          "request": {
            "qualname": "QueryRequest",
            "schema": {
              "type": "object",
              "properties": {
                "cursor": {"anyOf": [{"type": "string"}, {"type": "null"}]},
                "note": {"type": "string"}
              },
              "required": ["cursor"]
            }
          },
          "response": {
            "qualname": "QueryResult",
            "schema": {
              "type": "object",
              "properties": {"ok": {"type": "boolean"}},
              "required": ["ok"]
            }
          }
        }
      ]
    }
  ]
}`
	path := filepath.Join(t.TempDir(), "contract.json")
	if err := os.WriteFile(path, []byte(nullableContract), 0o644); err != nil {
		t.Fatal(err)
	}
	nullableDoc, err := contract.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	nullableSvc, err := nullableDoc.Select("")
	if err != nil {
		t.Fatal(err)
	}
	gotNullable := RenderPythonClient(nullableSvc, PythonOptions{})
	if strings.Contains(gotNullable, "| None | None") {
		t.Errorf("generated Python doubled | None:\n%s", gotNullable)
	}
	for _, want := range []string{
		"        cursor: str | None,\n        note: str | None = None,",
		"        _request_data: dict[str, object] = {\n            'cursor': cursor,\n        }",
		"        if note is not None:\n            _request_data['note'] = note",
		"        request = QueryRequest.model_validate(_request_data)",
	} {
		if !strings.Contains(gotNullable, want) {
			t.Errorf("nullable Python missing %q\n---\n%s", want, gotNullable)
		}
	}
}
