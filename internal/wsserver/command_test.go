package wsserver

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// A command the UI's types offer but no feature serves would only be answered
// with "not implemented yet".
func TestEveryBrowserCommandIsServed(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	directive := regexp.MustCompile(`(?m)^//wire:command (.+)$`)
	found := 0
	for _, file := range files {
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range directive.FindAllStringSubmatch(string(source), -1) {
			for name := range strings.FieldsSeq(match[1]) {
				found++
				if commandTable[name].run == nil {
					t.Errorf("%s: no feature serves command %q", file, name)
				}
			}
		}
	}
	if found == 0 {
		t.Fatal("found no browser commands")
	}
}

// encoding/json silently ignores a field that two embedded structs both have.
func TestClientMessageFeaturesShareNoField(t *testing.T) {
	names := func(typ reflect.Type) []string {
		var out []string
		for i := range typ.NumField() {
			field := typ.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if !field.Anonymous && name != "-" {
				out = append(out, name)
			}
		}
		return out
	}
	message := reflect.TypeFor[clientMessage]()
	owner := map[string]string{}
	for _, name := range names(message) {
		owner[name] = "clientMessage"
	}
	for i := range message.NumField() {
		feature := message.Field(i)
		if !feature.Anonymous {
			continue
		}
		for _, name := range names(feature.Type) {
			if other := owner[name]; other != "" && other != "clientMessage" {
				t.Errorf("%s and %s both decode %q; move it to clientMessage", other, feature.Name, name)
			} else if other == "" {
				owner[name] = feature.Name
			}
		}
	}
}
