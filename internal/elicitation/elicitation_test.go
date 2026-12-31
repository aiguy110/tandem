package elicitation

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func parse(t *testing.T, schema string) Request {
	t.Helper()
	fields, err := ParseSchema(json.RawMessage(schema))
	if err != nil {
		t.Fatal(err)
	}
	return Request{Fields: fields}
}

func TestParseSchemaKeepsOrderAndDropsEmptyChoice(t *testing.T) {
	r := parse(t, `{"type":"object","properties":{
		"zeta":{"type":"string","oneOf":[{"const":"","title":"\u2014"},{"const":"once","title":"Allow once"}],"default":""},
		"alpha":{"type":"string","enum":["A","B"],"enumNames":["Ay","Bee"]},
		"list":{"type":"array","items":{"type":"string","anyOf":[{"const":"x","title":"Ex"}]}}},
		"required":["zeta"]}`)
	if got := []string{r.Fields[0].Name, r.Fields[1].Name, r.Fields[2].Name}; !reflect.DeepEqual(got, []string{"zeta", "alpha", "list"}) {
		t.Fatalf("order = %v", got)
	}
	if want := []Choice{{Value: "once", Label: "Allow once"}}; !reflect.DeepEqual(r.Fields[0].Choices, want) || r.Fields[0].Default != nil {
		t.Fatalf("zeta = %+v", r.Fields[0])
	}
	if r.Fields[1].Choices[1].Label != "Bee" || r.Fields[2].Type != TypeChoices {
		t.Fatalf("fields = %+v", r.Fields)
	}
}

func TestParseSchemaRefusesWhatItCannotShow(t *testing.T) {
	for _, schema := range []string{
		`{"type":"array"}`,
		`{"type":"object","properties":{"a":{"type":"object"}}}`,
		`{"type":"object","properties":{"a":{"type":"array","items":{"type":"string"}}}}`,
		`{"type":"object","properties":{"a":{"type":"string","enum":[""]}}}`,
		`{"type":"object","properties":{},"required":["missing"]}`,
	} {
		if _, err := ParseSchema(json.RawMessage(schema)); err == nil {
			t.Errorf("accepted %s", schema)
		}
	}
}

func TestCheck(t *testing.T) {
	const schema = `{"type":"object","properties":{
		"pick":{"type":"string","enum":["a","b"]},"pick__other":{"type":"string"},
		"n":{"type":"integer","minimum":1,"maximum":5},
		"mail":{"type":"string","format":"email"},"day":{"type":"string","format":"date"},
		"note":{"type":"string","maxLength":3},"ok":{"type":"boolean"},
		"many":{"type":"array","minItems":1,"items":{"enum":["x","y"]}}},"required":["pick"]}`
	r := parse(t, schema)
	for _, tc := range []struct{ content, want, err string }{
		{content: `{"pick":"a"}`, want: `{"pick":"a"}`},
		{content: `{"pick":"a","note":"","n":3,"many":["x","x"]}`, want: `{"many":["x"],"n":3,"pick":"a"}`},
		{content: `{"pick":"","pick__other":"mine"}`, want: `{"pick__other":"mine"}`},
		{content: `{}`, err: "required"},
		{content: `{"pick":"c"}`, err: "offered"},
		{content: `{"pick":"a","n":1.5}`, err: "whole"},
		{content: `{"pick":"a","n":6}`, err: "at most"},
		{content: `{"pick":"a","mail":"nope"}`, err: "email"},
		{content: `{"pick":"a","day":"2026-02-30"}`, err: "date"},
		{content: `{"pick":"a","note":"long"}`, err: "at most"},
		{content: `{"pick":"a","ok":"true"}`, err: "yes or no"},
		{content: `{"pick":"a","many":[]}`, err: "at least"},
		{content: `{"pick":"a","extra":1}`, err: "no field"},
	} {
		var content map[string]any
		if err := json.Unmarshal([]byte(tc.content), &content); err != nil {
			t.Fatal(err)
		}
		got, err := r.Check(Answer{Action: ActionAccept, Content: content})
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: error %v, want %q", tc.content, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.content, err)
			continue
		}
		if b, _ := json.Marshal(got.Content); string(b) != tc.want {
			t.Errorf("%s: got %s", tc.content, b)
		}
		// The session and the adapter both check an answer.
		if again, err := r.Check(got); err != nil || !reflect.DeepEqual(again, got) {
			t.Errorf("%s: second check %+v, %v", tc.content, again, err)
		}
	}
	if got, err := r.Check(Answer{Action: ActionDecline, Content: map[string]any{"pick": "a"}}); err != nil || got.Content != nil {
		t.Errorf("decline = %+v, %v", got, err)
	}
}
