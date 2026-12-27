package vault

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const fakeFullItem = `{"object":"item","id":"i1","type":1,"name":"GitHub","notes":"secret notes","favorite":true,"futureProperty":{"big":12345678901234567890},
 "login":{"username":"me","password":"hunter2pw","fido2Credentials":[{"credentialId":"c"}],"uris":[{"match":3,"uri":"https://github.com/login"}]},
 "passwordHistory":[{"password":"old"}],"fields":[{"name":"pin","value":"9876","type":1,"linkedId":null},{"name":"flag","value":"true","type":2,"linkedId":null}]}`

var editReply = func(stdin []byte) ([]byte, error) {
	return base64.StdEncoding.DecodeString(string(stdin))
}

func TestVaultAddField(t *testing.T) {
	v, calls := fakeVault(t, nil)
	ctx := context.Background()
	const origin, secret = "https://github.com", `PRD-"quoted"-<&>-secret`
	add := func(origin, item, name, value string) error {
		return v.AddField(ctx, origin, item, name, []byte(value))
	}
	if err := add(origin, "i1", "cert", secret); !errors.Is(err, ErrLocked) {
		t.Fatalf("add while locked: %v", err)
	}
	if err := v.Unlock(ctx, []byte("correct")); err != nil {
		t.Fatal(err)
	}
	var sent []byte
	reply := editReply
	defer func() { editReply = reply }()
	editReply = func(stdin []byte) ([]byte, error) {
		out, err := reply(stdin)
		sent = append([]byte(nil), out...)
		return out, err
	}
	for name, err := range map[string]error{
		"existing hidden field":  add(origin, "i1", "pin", secret),
		"existing boolean field": add(origin, "i1", "flag", secret),
		"reserved name":          add(origin, "i1", "password", secret),
		"other origin":           add("https://evil.example", "i1", "cert", secret),
		"unknown item":           add(origin, "i9", "cert", secret),
		"empty value":            add(origin, "i1", "cert", ""),
		"long value":             add(origin, "i1", "cert", strings.Repeat("x", MaxFieldBytes+1)),
	} {
		if err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if sent != nil {
		t.Fatal("a refused field was saved")
	}
	*calls = nil
	if err := add(origin, "i1", "cert", secret); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(*calls, " "); got != "sync list get edit" {
		t.Fatalf("bw calls = %s", got)
	}
	decode := func(raw string) map[string]any {
		var m map[string]any
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	want, got := decode(fakeFullItem), decode(string(sent))
	want["fields"] = append(want["fields"].([]any), map[string]any{"name": "cert", "value": secret, "type": json.Number("1"), "linkedId": nil})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("saved item = %s", sent)
	}
	editReply = func([]byte) ([]byte, error) { return []byte(fakeFullItem), nil }
	if err := add(origin, "i1", "cert", secret); err == nil {
		t.Fatal("accepted a reply without the new field")
	}
}
