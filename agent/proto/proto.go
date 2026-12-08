// SPDX-License-Identifier: AGPL-3.0-only

// Package proto is the agent contract: the JSON schemas of every operation, embedded in the agent binary and
// importable by the backend. The .json files are the source of truth.
package proto

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// ContractVersion follows semantic versioning. The backend refuses an agent with a different major version.
const ContractVersion = "2.0.0"

// Files holds request.schema.json, response.schema.json, version.schema.json and ops/<name>.json.
//
//go:embed *.json ops/*.json
var Files embed.FS

const baseURL = "https://ananas.invalid/proto/"

// extra are the schema trees of the compiled-in modules of an edition, each holding ops/<name>.json.
var extra []fs.FS

// AddOps adds the operation schemas of a module built outside this package (the Pro modules): files is a tree
// holding ops/<name>.json. Only the main function of an edition calls it, before anything is registered; a name
// already known is refused, so a module cannot replace a core schema.
func AddOps(files fs.FS) error {
	entries, err := fs.ReadDir(files, "ops")
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, n := range OpNames() {
		known[n] = true
	}
	for _, e := range entries {
		if n := strings.TrimSuffix(e.Name(), ".json"); known[n] {
			return fmt.Errorf("operation schema %s exists already", n)
		}
	}
	extra = append(extra, files)
	return nil
}

func readFile(name string) ([]byte, error) {
	data, err := Files.ReadFile(name)
	for _, f := range extra {
		if err == nil {
			break
		}
		data, err = fs.ReadFile(f, name)
	}
	return data, err
}

// OpNames lists the operations that have a schema, sorted.
func OpNames() []string {
	entries, err := fs.ReadDir(Files, "ops")
	if err != nil {
		panic(err) // embedded directory: cannot fail
	}
	for _, f := range extra {
		more, _ := fs.ReadDir(f, "ops")
		entries = append(entries, more...)
	}
	var names []string
	for _, e := range entries {
		names = append(names, strings.TrimSuffix(e.Name(), ".json"))
	}
	sort.Strings(names)
	return names
}

// OpSchemas are the compiled schemas of one operation.
type OpSchemas struct {
	Params *jsonschema.Schema
	Result *jsonschema.Schema
	Stream bool
	// Binary is "in" (the request body carries the bytes) or "out" (the reply does) for the binary operations of
	// empty otherwise.
	Binary string
}

func newCompiler(file string) (*jsonschema.Compiler, any, error) {
	data, err := readFile(file)
	if err != nil {
		return nil, nil, err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", file, err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	if err := c.AddResource(baseURL+file, doc); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", file, err)
	}
	return c, doc, nil
}

// Op compiles the schemas of the named operation.
func Op(name string) (*OpSchemas, error) {
	file := "ops/" + name + ".json"
	c, doc, err := newCompiler(file)
	if err != nil {
		return nil, err
	}
	params, err := c.Compile(baseURL + file + "#/$defs/params")
	if err != nil {
		return nil, err
	}
	result, err := c.Compile(baseURL + file + "#/$defs/result")
	if err != nil {
		return nil, err
	}
	stream, _ := doc.(map[string]any)["x-ananas-stream"].(bool)
	binary, _ := doc.(map[string]any)["x-ananas-binary"].(string)
	if binary != "" && binary != "in" && binary != "out" {
		return nil, fmt.Errorf("%s: x-ananas-binary must be \"in\" or \"out\"", file)
	}
	return &OpSchemas{Params: params, Result: result, Stream: stream, Binary: binary}, nil
}

// Document compiles one of the top-level schemas, for example "request.schema.json".
func Document(file string) (*jsonschema.Schema, error) {
	c, _, err := newCompiler(file)
	if err != nil {
		return nil, err
	}
	return c.Compile(baseURL + file)
}

// Validate checks a JSON document against a compiled schema.
func Validate(schema *jsonschema.Schema, jsonDoc []byte) error {
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(jsonDoc))
	if err != nil {
		return err
	}
	return schema.Validate(v)
}
