// SPDX-License-Identifier: AGPL-3.0-only

package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

// every reply the integration tests receive is checked against api/openapi.yaml. A 2xx reply
// must be documented for its path, method and status; an error reply must match the documented schema, or
// the shared Error schema when the status is not listed for that operation.

const docURL = "file:///openapi.json"

type contract struct {
	doc      map[string]any
	compiler *jsonschema.Compiler
	paths    []contractPath
	mu       sync.Mutex
	cache    map[string]*jsonschema.Schema
}

type contractPath struct {
	re   *regexp.Regexp
	name string
}

var (
	contractOnce sync.Once
	theContract  *contract
	contractErr  error
)

func loadContract() (*contract, error) {
	contractOnce.Do(func() {
		_, file, _, _ := runtime.Caller(0)
		raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "api", "openapi.yaml"))
		if err != nil {
			contractErr = err
			return
		}
		var y any
		if err := yaml.Unmarshal(raw, &y); err != nil {
			contractErr = err
			return
		}
		doc, _ := normalize(y).(map[string]any)
		c := &contract{doc: doc, compiler: jsonschema.NewCompiler(), cache: map[string]*jsonschema.Schema{}}
		if err := c.compiler.AddResource(docURL, doc); err != nil {
			contractErr = err
			return
		}
		paths, _ := doc["paths"].(map[string]any)
		for name := range paths {
			// {param} matches one path segment; everything else is literal.
			expr := regexp.MustCompile(`\\\{[a-z_]+\\\}`).ReplaceAllString(regexp.QuoteMeta(name), `[^/]+`)
			c.paths = append(c.paths, contractPath{re: regexp.MustCompile("^" + expr + "$"), name: name})
		}
		theContract = c
	})
	return theContract, contractErr
}

// normalize turns YAML maps into JSON-shaped maps with string keys (status codes are integers in YAML).
func normalize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = normalize(e)
		}
		return x
	case map[any]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[fmt.Sprint(k)] = normalize(e)
		}
		return m
	case []any:
		for i := range x {
			x[i] = normalize(x[i])
		}
		return x
	case int:
		return json.Number(strconv.Itoa(x))
	case float64:
		return json.Number(strconv.FormatFloat(x, 'g', -1, 64))
	}
	return v
}

func pointerEscape(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

func (c *contract) schema(ptr string) (*jsonschema.Schema, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.cache[ptr]; s != nil {
		return s, nil
	}
	s, err := c.compiler.Compile(docURL + "#" + ptr)
	if err != nil {
		return nil, err
	}
	c.cache[ptr] = s
	return s, nil
}

// resolve follows a local $ref of a response object, returning the target and its JSON pointer.
func (c *contract) resolve(v any, ptr string) (map[string]any, string) {
	m, _ := v.(map[string]any)
	if ref, ok := m["$ref"].(string); ok && strings.HasPrefix(ref, "#/") {
		cur := any(c.doc)
		for _, part := range strings.Split(ref[2:], "/") {
			part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			cur = cur.(map[string]any)[part]
		}
		m, _ = cur.(map[string]any)
		ptr = ref[1:]
	}
	return m, ptr
}

// check returns why a reply does not match the contract, or nil.
func (c *contract) check(method, path string, status int, contentType string, body []byte) error {
	const base = "/api/v1"
	if !strings.HasPrefix(path, base+"/") {
		return nil // the static frontend is not part of the API contract
	}
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	path = strings.TrimPrefix(path, base)

	var responses map[string]any
	var opPtr string
	for _, p := range c.paths {
		if !p.re.MatchString(path) {
			continue
		}
		item := c.doc["paths"].(map[string]any)[p.name].(map[string]any)
		if op, ok := item[strings.ToLower(method)].(map[string]any); ok {
			responses, _ = op["responses"].(map[string]any)
			opPtr = "/paths/" + pointerEscape(p.name) + "/" + strings.ToLower(method) + "/responses"
			break
		}
	}

	resp, ptr := any(nil), ""
	if responses != nil {
		for _, key := range []string{strconv.Itoa(status), fmt.Sprintf("%dXX", status/100), "default"} {
			if r, ok := responses[key]; ok {
				resp, ptr = r, opPtr+"/"+pointerEscape(key)
				break
			}
		}
	}
	if resp == nil {
		if status < 400 {
			return fmt.Errorf("%s %s answered %d, which the contract does not document", method, path, status)
		}
		return c.validate("/components/schemas/Error", body)
	}
	rm, ptr := c.resolve(resp, ptr)
	content, _ := rm["content"].(map[string]any)
	if len(content) == 0 {
		if len(bytes.TrimSpace(body)) > 0 {
			return fmt.Errorf("%s %s %d: the contract documents no body, got %q", method, path, status, body)
		}
		return nil
	}
	mt, _, _ := mime.ParseMediaType(contentType)
	if _, ok := content[mt]; !ok && content["*/*"] == nil {
		return fmt.Errorf("%s %s %d: content type %q is not documented", method, path, status, contentType)
	}
	if mt != "application/json" {
		return nil
	}
	if err := c.validate(ptr+"/content/"+pointerEscape(mt)+"/schema", body); err != nil {
		return fmt.Errorf("%s %s %d: %w", method, path, status, err)
	}
	return nil
}

func (c *contract) validate(ptr string, body []byte) error {
	s, err := c.schema(ptr)
	if err != nil {
		return fmt.Errorf("schema %s: %w", ptr, err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("body is not JSON: %v: %q", err, body)
	}
	if err := s.Validate(inst); err != nil {
		return fmt.Errorf("body does not match %s: %v\nbody: %s", ptr, err, body)
	}
	return nil
}

// checkContract fails the test when a reply does not match api/openapi.yaml.
func checkContract(t testing.TB, method, path string, status int, contentType string, body []byte) {
	t.Helper()
	c, err := loadContract()
	if err != nil {
		t.Fatalf("api/openapi.yaml: %v", err)
	}
	if err := c.check(method, path, status, contentType, body); err != nil {
		t.Errorf("contract: %v", err)
	}
}

// The checker itself refuses what it must refuse.
func TestContractChecker(t *testing.T) {
	c, err := loadContract()
	if err != nil {
		t.Fatal(err)
	}
	ok := []struct {
		method, path string
		status       int
		body         string
	}{
		{"GET", "/api/v1/health", 200, `{"status":"ok","version":"1"}`},
		{"GET", "/api/v1/jobs/abc", 404, `{"error":{"code":"not_found","message":"No such job"}}`},
		{"GET", "/api/v1/nowhere", 404, `{"error":{"code":"not_found","message":"x"}}`},
		{"GET", "/index.html", 200, `<html>`},
	}
	for _, x := range ok {
		if err := c.check(x.method, x.path, x.status, "application/json", []byte(x.body)); err != nil {
			t.Errorf("%s %s: %v", x.method, x.path, err)
		}
	}
	bad := []struct {
		method, path string
		status       int
		body         string
	}{
		{"GET", "/api/v1/health", 200, `{"status":1}`},                // wrong type
		{"GET", "/api/v1/health", 299, `{}`},                          // undocumented success
		{"GET", "/api/v1/nowhere", 200, `{}`},                         // undocumented path
		{"GET", "/api/v1/jobs/abc", 404, `{"oops":true}`},             // error without the Error shape
		{"POST", "/api/v1/auth/logout", 204, `{"unexpected":"body"}`}, // body where none is documented
	}
	for _, x := range bad {
		if err := c.check(x.method, x.path, x.status, "application/json", []byte(x.body)); err == nil {
			t.Errorf("%s %s %d %s accepted", x.method, x.path, x.status, x.body)
		}
	}
}
