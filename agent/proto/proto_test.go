// SPDX-License-Identifier: AGPL-3.0-only

package proto

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

func TestEveryOperationSchemaCompiles(t *testing.T) {
	names := OpNames()
	if len(names) == 0 {
		t.Fatal("no operation schemas embedded")
	}
	nameRe := regexp.MustCompile(`^[a-z][a-z0-9]*(\.[a-z][a-z0-9]*)+$`)
	for _, name := range names {
		if !nameRe.MatchString(name) {
			t.Errorf("%s: invalid operation name", name)
		}
		schemas, err := Op(name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		// Parameters are a closed object: an unknown key is always an error.
		if err := Validate(schemas.Params, []byte(`{"ananas_unknown_key":1}`)); err == nil {
			t.Errorf("%s: params accept unknown keys", name)
		}
		if err := Validate(schemas.Params, []byte(`[]`)); err == nil {
			t.Errorf("%s: params accept a non-object", name)
		}
		data, _ := Files.ReadFile("ops/" + name + ".json")
		var doc struct {
			Title  string `json:"title"`
			ID     string `json:"$id"`
			Stream *bool  `json:"x-ananas-stream"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Title != name || !strings.HasSuffix(doc.ID, "/ops/"+name+".json") || doc.Stream == nil {
			t.Errorf("%s: title, $id or x-ananas-stream inconsistent with the file name", name)
		}
	}
}

func TestOpUnknown(t *testing.T) {
	for _, name := range []string{"sys.shell", "", "../request.schema", "sys.info.json"} {
		if _, err := Op(name); err == nil {
			t.Errorf("Op(%q) succeeded", name)
		}
	}
}

func TestRequestSchema(t *testing.T) {
	schema, err := Document("request.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	good := []string{
		`{"request_id":"a1","user":"admin"}`,
		`{"request_id":"3f2b9c1e-0d4a-4b7e-9a51-1c2d3e4f5a6b","user":"marco@ananas","params":{}}`,
	}
	bad := []string{
		`{}`, `{"request_id":"a1"}`, `{"user":"admin"}`, `{"request_id":"","user":"admin"}`,
		`{"request_id":"a b","user":"admin"}`, `{"request_id":"a1","user":"ad min"}`,
		`{"request_id":"a1","user":"admin","params":[]}`, `{"request_id":"a1","user":"admin","x":1}`,
		`{"request_id":"` + strings.Repeat("a", 65) + `","user":"admin"}`,
		`{"request_id":"a1\n","user":"admin"}`, `{"request_id":"-a","user":"admin"}`,
		`{"request_id":1,"user":"admin"}`,
	}
	for _, doc := range good {
		if err := Validate(schema, []byte(doc)); err != nil {
			t.Errorf("%s rejected: %v", doc, err)
		}
	}
	for _, doc := range bad {
		if err := Validate(schema, []byte(doc)); err == nil {
			t.Errorf("%s accepted", doc)
		}
	}
}

func TestResponseSchema(t *testing.T) {
	schema, err := Document("response.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	good := []string{
		`{"ok":true,"request_id":"a","result":{}}`,
		`{"ok":false,"request_id":"a","error":{"code":"not_found","message":"x"}}`,
	}
	bad := []string{
		`{"ok":true,"request_id":"a"}`,
		`{"ok":true,"request_id":"a","error":{"code":"internal","message":"x"}}`,
		`{"ok":false,"request_id":"a","result":{}}`,
		`{"ok":false,"request_id":"a","error":{"code":"made_up","message":"x"}}`,
		`{"ok":true,"request_id":"a","result":{},"error":{"code":"internal","message":"x"}}`,
	}
	for _, doc := range good {
		if err := Validate(schema, []byte(doc)); err != nil {
			t.Errorf("%s rejected: %v", doc, err)
		}
	}
	for _, doc := range bad {
		if err := Validate(schema, []byte(doc)); err == nil {
			t.Errorf("%s accepted", doc)
		}
	}
}

func TestContractVersionIsSemver(t *testing.T) {
	if !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(ContractVersion) {
		t.Errorf("ContractVersion = %q", ContractVersion)
	}
}
