// Package elicitation models the questions an MCP server, or an agent itself,
// asks the user mid-turn: a message plus a flat form. It parses the schema of
// an MCP or ACP `elicitation/create` in form mode and checks answers to it.
package elicitation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Actions a user can answer with. Only ActionAccept carries content.
//
//ts:name ElicitationAction
const (
	ActionAccept  = "accept"
	ActionDecline = "decline"
	ActionCancel  = "cancel"
)

// Field types after parsing: a string limited to listed values is a choice,
// an array of them choices.
//
//ts:name ElicitationFieldType
const (
	TypeString  = "string"
	TypeNumber  = "number"
	TypeInteger = "integer"
	TypeBoolean = "boolean"
	TypeChoice  = "choice"
	TypeChoices = "choices"
)

const (
	maxFields  = 100
	maxChoices = 1000
	// otherSuffix names the free-text companion omp adds to a choice that
	// offers "Other": `<field>__other`.
	otherSuffix = "__other"
)

// Choice is one value a choice field offers.
//
//ts:name ElicitationChoice
type Choice struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// Field is one input of a form.
//
//ts:name ElicitationField
type Field struct {
	Name        string   `json:"name"`
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Type        string   `json:"type" ts:"ElicitationFieldType"`
	Required    bool     `json:"required,omitempty"`
	Format      string   `json:"format,omitempty"`
	MinLength   *int     `json:"minLength,omitempty"`
	MaxLength   *int     `json:"maxLength,omitempty"`
	Minimum     *float64 `json:"minimum,omitempty"`
	Maximum     *float64 `json:"maximum,omitempty"`
	MinItems    *int     `json:"minItems,omitempty"`
	MaxItems    *int     `json:"maxItems,omitempty"`
	Choices     []Choice `json:"choices,omitempty"`
	// Default is the server's suggestion. Choices show it as a hint and never
	// start selected, so that submitting untouched approves nothing.
	Default any `json:"default,omitempty"`
	// Other names the text field that can answer a choice instead.
	Other string `json:"other,omitempty"`
}

// Label is the field's human name.
func (f Field) Label() string {
	if f.Title != "" {
		return f.Title
	}
	return f.Name
}

// Request is one open question.
//
//ts:name Elicitation
type Request struct {
	// Server is the MCP server asking, empty when unknown or when the agent
	// itself asks (Agent).
	Server string `json:"server,omitempty"`
	// Inferred marks a Server guessed from the running tool call.
	Inferred bool `json:"inferred,omitempty"`
	// Agent marks a question of the agent's own, such as a plan approval.
	Agent   bool    `json:"agent,omitempty"`
	Message string  `json:"message"`
	Fields  []Field `json:"fields" ts:"nonnull"`
	// RaisedAt is Unix milliseconds.
	RaisedAt int64 `json:"raisedAt,omitempty"`
}

// Asker names who asks, for a sentence.
func (r Request) Asker() string {
	switch {
	case r.Server != "":
		return r.Server
	case r.Agent:
		return "The agent"
	default:
		return "An MCP server or the agent"
	}
}

// Title is a one-line summary for places that do not show the form.
func (r Request) Title() string { return r.Asker() + " asks for your input" }

// Answer is what the user decided.
type Answer struct {
	Action  string         `json:"action"`
	Content map[string]any `json:"content,omitempty"`
}

// Result is the MCP and ACP response for the answer.
func (a Answer) Result() map[string]any {
	if a.Action != ActionAccept {
		return map[string]any{"action": a.Action}
	}
	content := a.Content
	if content == nil {
		content = map[string]any{}
	}
	return map[string]any{"action": a.Action, "content": content}
}

// ButtonField is the form's only field when it is one required single choice,
// which clients show as one button per choice.
func (r Request) ButtonField() (Field, bool) {
	if len(r.Fields) != 1 || !r.Fields[0].Required {
		return Field{}, false
	}
	f := r.Fields[0]
	return f, f.Type == TypeChoice || f.Type == TypeBoolean
}

type rawChoice struct {
	Const       string `json:"const"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

type rawField struct {
	Type        string      `json:"type"`
	Title       string      `json:"title"`
	Description string      `json:"description"`
	Format      string      `json:"format"`
	MinLength   *int        `json:"minLength"`
	MaxLength   *int        `json:"maxLength"`
	Minimum     *float64    `json:"minimum"`
	Maximum     *float64    `json:"maximum"`
	MinItems    *int        `json:"minItems"`
	MaxItems    *int        `json:"maxItems"`
	Enum        []string    `json:"enum"`
	EnumNames   []string    `json:"enumNames"`
	OneOf       []rawChoice `json:"oneOf"`
	AnyOf       []rawChoice `json:"anyOf"`
	Items       *rawField   `json:"items"`
	Default     any         `json:"default"`
}

// ParseSchema reads a form's requestedSchema, keeping the order in which the
// server listed its properties. It refuses anything it could not render.
func ParseSchema(raw json.RawMessage) ([]Field, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return []Field{}, nil
	}
	var schema struct {
		Type       string          `json:"type"`
		Properties json.RawMessage `json:"properties"`
		Required   []string        `json:"required"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, fmt.Errorf("requestedSchema: %w", err)
	}
	if schema.Type != "" && schema.Type != "object" {
		return nil, fmt.Errorf("requestedSchema: type %q is not object", schema.Type)
	}
	fields := []Field{}
	seen := make(map[string]bool)
	if err := eachProperty(schema.Properties, func(name string, value json.RawMessage) error {
		if seen[name] {
			return fmt.Errorf("field %q is listed twice", name)
		}
		seen[name] = true
		if len(fields) == maxFields {
			return fmt.Errorf("more than %d fields", maxFields)
		}
		field, err := parseField(name, value, slices.Contains(schema.Required, name))
		if err != nil {
			return err
		}
		fields = append(fields, field)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("requestedSchema: %w", err)
	}
	for _, name := range schema.Required {
		if !seen[name] {
			return nil, fmt.Errorf("requestedSchema: required field %q is not defined", name)
		}
	}
	for i, field := range fields {
		other := field.Name + otherSuffix
		if (field.Type == TypeChoice || field.Type == TypeChoices) && slices.ContainsFunc(fields, func(f Field) bool { return f.Name == other && f.Type == TypeString }) {
			fields[i].Other = other
		}
	}
	return fields, nil
}

func eachProperty(raw json.RawMessage, visit func(string, json.RawMessage) error) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') {
		return errors.New("properties is not an object")
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		if err := visit(token.(string), value); err != nil {
			return err
		}
	}
	return nil
}

func parseField(name string, raw json.RawMessage, required bool) (Field, error) {
	var in rawField
	if err := json.Unmarshal(raw, &in); err != nil {
		return Field{}, fmt.Errorf("field %q: %w", name, err)
	}
	field := Field{Name: name, Title: in.Title, Description: in.Description, Type: in.Type, Required: required, Format: in.Format,
		MinLength: in.MinLength, MaxLength: in.MaxLength, Minimum: in.Minimum, Maximum: in.Maximum, MinItems: in.MinItems, MaxItems: in.MaxItems, Default: in.Default}
	switch in.Type {
	case TypeString:
		if in.Enum != nil || in.OneOf != nil {
			field.Type = TypeChoice
			field.Choices = choices(in.OneOf, in.Enum, in.EnumNames)
			// Harnesses add an empty choice so that nothing starts selected.
			// Tandem's cards do not need it, and it is no answer.
			field.Choices = slices.DeleteFunc(field.Choices, func(c Choice) bool { return c.Value == "" })
			if field.Default == "" {
				field.Default = nil
			}
		}
	case TypeNumber, TypeInteger, TypeBoolean:
	case "array":
		if in.Items == nil {
			return Field{}, fmt.Errorf("field %q: a list without choices is not supported", name)
		}
		titled := in.Items.AnyOf
		if titled == nil {
			titled = in.Items.OneOf
		}
		field.Type = TypeChoices
		field.Choices = choices(titled, in.Items.Enum, in.Items.EnumNames)
	default:
		return Field{}, fmt.Errorf("field %q: type %q is not supported", name, in.Type)
	}
	if field.Type == TypeChoice || field.Type == TypeChoices {
		if len(field.Choices) == 0 {
			return Field{}, fmt.Errorf("field %q: offers no choices", name)
		}
		if len(field.Choices) > maxChoices {
			return Field{}, fmt.Errorf("field %q: more than %d choices", name, maxChoices)
		}
	}
	return field, nil
}

func choices(titled []rawChoice, values, names []string) []Choice {
	if titled != nil {
		out := make([]Choice, 0, len(titled))
		for _, c := range titled {
			label := c.Title
			if label == "" {
				label = c.Const
			}
			out = append(out, Choice{Value: c.Const, Label: label, Description: c.Description})
		}
		return out
	}
	out := make([]Choice, 0, len(values))
	for i, value := range values {
		label := value
		// Names that do not line up with the values label nothing.
		if len(names) == len(values) && names[i] != "" {
			label = names[i]
		}
		out = append(out, Choice{Value: value, Label: label})
	}
	return out
}

// Check validates an answer against the form and returns it with only the
// form's own fields, empty optional ones left out.
func (r Request) Check(answer Answer) (Answer, error) {
	switch answer.Action {
	case ActionDecline, ActionCancel:
		return Answer{Action: answer.Action}, nil
	case ActionAccept:
	default:
		return Answer{}, fmt.Errorf("unknown elicitation action %q", answer.Action)
	}
	for name := range answer.Content {
		if !slices.ContainsFunc(r.Fields, func(f Field) bool { return f.Name == name }) {
			return Answer{}, fmt.Errorf("the form has no field %q", name)
		}
	}
	out := Answer{Action: ActionAccept, Content: make(map[string]any, len(r.Fields))}
	for _, field := range r.Fields {
		value, given := answer.Content[field.Name]
		if text, ok := value.(string); value == nil || ok && text == "" && field.Type != TypeString {
			given = false
		} else if ok && text == "" && !field.Required {
			given = false
		}
		if !given {
			if !field.Required {
				continue
			}
			if text, ok := answer.Content[field.Other].(string); field.Other != "" && ok && strings.TrimSpace(text) != "" {
				continue
			}
			if field.Type == TypeChoices {
				// No selection is itself an answer to a required list.
				value = []any{}
			} else {
				return Answer{}, fmt.Errorf("%s is required", field.Label())
			}
		}
		checked, err := field.Check(value)
		if err != nil {
			return Answer{}, fmt.Errorf("%s %w", field.Label(), err)
		}
		out.Content[field.Name] = checked
	}
	return out, nil
}

// Check validates one field's answer: text, a float64, a bool, or choice values.
// The error continues a sentence about the answer.
func (f Field) Check(value any) (any, error) {
	switch f.Type {
	case TypeString:
		text, ok := value.(string)
		if !ok {
			return nil, errors.New("must be text")
		}
		n := utf8.RuneCountInString(text)
		if f.Required && strings.TrimSpace(text) == "" {
			return nil, errors.New("is required")
		}
		if f.MinLength != nil && n < *f.MinLength {
			return nil, fmt.Errorf("must have at least %d characters", *f.MinLength)
		}
		if f.MaxLength != nil && n > *f.MaxLength {
			return nil, fmt.Errorf("must have at most %d characters", *f.MaxLength)
		}
		return text, checkFormat(f.Format, text)
	case TypeNumber, TypeInteger:
		number, ok := value.(float64)
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) {
			return nil, errors.New("must be a number")
		}
		if f.Type == TypeInteger && number != math.Trunc(number) {
			return nil, errors.New("must be a whole number")
		}
		if f.Minimum != nil && number < *f.Minimum {
			return nil, fmt.Errorf("must be at least %v", *f.Minimum)
		}
		if f.Maximum != nil && number > *f.Maximum {
			return nil, fmt.Errorf("must be at most %v", *f.Maximum)
		}
		return number, nil
	case TypeBoolean:
		if _, ok := value.(bool); !ok {
			return nil, errors.New("must be yes or no")
		}
		return value, nil
	case TypeChoice:
		text, ok := value.(string)
		if !ok || !f.offers(text) {
			return nil, errors.New("must be one of the offered choices")
		}
		return text, nil
	case TypeChoices:
		if texts, ok := value.([]string); ok { // already checked once
			items := make([]any, len(texts))
			for i, text := range texts {
				items[i] = text
			}
			value = items
		}
		items, ok := value.([]any)
		if !ok {
			return nil, errors.New("must be a list of the offered choices")
		}
		picked := make([]string, 0, len(items))
		for _, item := range items {
			text, ok := item.(string)
			if !ok || !f.offers(text) {
				return nil, errors.New("must hold only offered choices")
			}
			if !slices.Contains(picked, text) {
				picked = append(picked, text)
			}
		}
		if f.MinItems != nil && len(picked) < *f.MinItems {
			return nil, fmt.Errorf("needs at least %d selected", *f.MinItems)
		}
		if f.MaxItems != nil && len(picked) > *f.MaxItems {
			return nil, fmt.Errorf("allows at most %d selected", *f.MaxItems)
		}
		return picked, nil
	}
	return nil, fmt.Errorf("has unsupported type %q", f.Type)
}

func (f Field) offers(value string) bool {
	return slices.ContainsFunc(f.Choices, func(c Choice) bool { return c.Value == value })
}

func checkFormat(format, text string) error {
	switch format {
	case "email":
		if address, err := mail.ParseAddress(text); err != nil || address.Address != text {
			return errors.New("must be an email address")
		}
	case "uri":
		if u, err := url.Parse(text); err != nil || !u.IsAbs() {
			return errors.New("must be a full URL")
		}
	case "date":
		if _, err := time.Parse(time.DateOnly, text); err != nil {
			return errors.New("must be a date like 2026-01-31")
		}
	case "date-time":
		if _, err := time.Parse(time.RFC3339, text); err != nil {
			return errors.New("must be a date and time like 2026-01-31T15:04:05Z")
		}
	}
	return nil
}
