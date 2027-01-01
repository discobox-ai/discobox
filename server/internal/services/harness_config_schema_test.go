package services

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/discobox-ai/discobox/api/openapi"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// The harness config the API serves is decoded from the stored type's JSON, and
// its decoder skips a field the schema does not have (ADR 27-01-01-612 §4). So
// a stored field the schema lacks would be dropped with no error. Give a new
// field either a property in the schema or the JSON tag "-".
func TestEveryServedHarnessConfigFieldIsInTheSchema(t *testing.T) {
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]yaml.Node `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(openapi.ServerYAML, &doc); err != nil {
		t.Fatal(err)
	}
	properties := doc.Components.Schemas["HarnessConfig"].Properties
	if len(properties) == 0 {
		t.Fatal("the contract has no HarnessConfig properties")
	}
	fields := jsonFieldNames(reflect.TypeFor[model.HarnessConfig]())
	if len(fields) < 10 {
		t.Fatalf("read only %d fields from the stored type", len(fields))
	}
	for _, name := range fields {
		if _, ok := properties[name]; !ok {
			t.Errorf("model.HarnessConfig encodes %q, which the HarnessConfig schema does not have", name)
		}
	}
}

// jsonFieldNames are the keys encoding/json writes for a struct, including
// those of a struct embedded in it with no name of its own.
func jsonFieldNames(typ reflect.Type) []string {
	var names []string
	for field := range typ.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		switch {
		case name == "-" || !field.IsExported() && !field.Anonymous:
		case field.Anonymous && name == "":
			names = append(names, jsonFieldNames(field.Type)...)
		case name == "":
			names = append(names, field.Name)
		default:
			names = append(names, name)
		}
	}
	return names
}
