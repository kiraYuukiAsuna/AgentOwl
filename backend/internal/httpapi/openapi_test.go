package httpapi

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestOpenAPIOperationIDsAreUnique(t *testing.T) {
	_, current, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to locate test file")
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(current), "..", "..", "api", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		OpenAPI string                               `yaml:"openapi"`
		Paths   map[string]map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.OpenAPI != "3.1.0" {
		t.Fatalf("unexpected openapi version: %q", doc.OpenAPI)
	}
	if len(doc.Paths) == 0 {
		t.Fatal("openapi paths are missing")
	}
	methods := map[string]bool{"get": true, "post": true, "put": true, "patch": true, "delete": true, "head": true, "options": true}
	seen := map[string]string{}
	for path, ops := range doc.Paths {
		for method, op := range ops {
			if !methods[method] {
				continue
			}
			id, _ := op["operationId"].(string)
			if id == "" {
				t.Fatalf("missing operationId for %s %s", method, path)
			}
			if prev, dup := seen[id]; dup {
				t.Fatalf("duplicate operationId %q on %s %s and %s", id, method, path, prev)
			}
			seen[id] = method + " " + path
		}
	}
}

func TestComposeYAMLValid(t *testing.T) {
	_, current, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to locate test file")
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(current), "..", "..", "..", "deploy", "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse deploy/compose.yaml: %v", err)
	}
	for _, svc := range []string{"postgres", "redis", "migrate", "api", "worker", "web", "runner-controller"} {
		if _, ok := doc.Services[svc]; !ok {
			t.Fatalf("missing service %q in deploy/compose.yaml", svc)
		}
	}
}
