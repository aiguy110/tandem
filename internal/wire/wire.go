// Package wire encodes what the daemon sends to browsers, and is the contract
// internal/wiregen reads to generate the UI's types (ui/src/wire.gen.ts).
//
// The generator emits every type with a MessageType or EventKind method, every
// struct marked `//wire:command`, and all types they refer to. Directives go
// in a declaration's doc comment:
//
//	//wire:command set_mode      the struct is the command set_mode from the
//	                             browser; several names may share one shape
//	//wire:tags a b              the values MessageType or EventKind returns,
//	                             when the method returns a field
//	//ts:name SessionSummary     the TypeScript name, if not the Go name
//	//ts:type 'a' | 'b'          the TypeScript type, if Go cannot express it
//	//ts:export                  emit a type or constant nothing refers to
//	//ts:name TriggerStatus      on a const block: a type with its values
//
// A slice, map or pointer without omitempty or omitzero can be sent as null,
// and its generated type says so. The `ts` struct tag adjusts one field: the
// words nonnull (the daemon never leaves it nil), optional (older hosts omit
// it) and unchecked (a command field the decoder reads differently), in any
// number and separated by commas, then a TypeScript type to use instead. A
// field tagged `ts:"-"` is not for the browser.
package wire

//go:generate go run ../wiregen -C ../.. -o ../../ui/src/wire.gen.ts

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Message is a message to browsers. Its type is sent as "t".
type Message interface{ MessageType() string }

// Event is a session event, stored in the event log and sent to browsers. Its
// kind is sent as "kind".
type Event interface{ EventKind() string }

// Encode marshals v, which must encode as an object, with the string fields
// given as name, value pairs in front.
func Encode(v any, fields ...string) ([]byte, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if len(body) < 2 || body[0] != '{' {
		return nil, fmt.Errorf("%T does not encode as an object", v)
	}
	if fields[1] == "" {
		return nil, errors.New("message without a " + fields[0])
	}
	out := make([]byte, 0, len(body)+32*len(fields))
	for i := 0; i < len(fields); i += 2 {
		if i == 0 {
			out = append(out, '{', '"')
		} else {
			out = append(out, ',', '"')
		}
		out = append(out, fields[i]...)
		out = append(out, '"', ':')
		value, err := json.Marshal(fields[i+1])
		if err != nil {
			return nil, err
		}
		out = append(out, value...)
	}
	if len(body) > 2 {
		out = append(out, ',')
	}
	return append(out, body[1:]...), nil
}
