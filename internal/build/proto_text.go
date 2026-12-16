package build

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

type protoNamespace struct{}

var protoModule protoNamespace
var encodeTextMethod = starlark.NewBuiltin("encode_text", encodeText).BindReceiver(protoModule)

func (protoNamespace) Type() string { return "proto" }
func (protoNamespace) String() string {
	return "<unknown object com.google.devtools.build.lib.packages.Proto>"
}
func (protoNamespace) Freeze()               {}
func (protoNamespace) Truth() starlark.Bool  { return true }
func (protoNamespace) Hash() (uint32, error) { return 0, nil }
func (protoNamespace) AttrNames() []string   { return []string{"encode_text"} }
func (protoNamespace) Attr(name string) (starlark.Value, error) {
	if name == "encode_text" {
		return encodeTextMethod, nil
	}
	return nil, nil
}

func encodeText(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var x starlark.Value
	if err := starlark.UnpackPositionalArgs(fn.Name(), args, kwargs, 1, &x); err != nil {
		return nil, err
	}
	var enc textEncoder
	if err := enc.message("", x); err != nil {
		return nil, fmt.Errorf("encode_text: %w", err)
	}
	return starlark.String(enc.String()), nil
}

type textEncoder struct {
	strings.Builder
	stack []*starlarkstruct.Struct
}

func (e *textEncoder) message(indent string, x starlark.Value) error {
	switch v := x.(type) {
	case *starlarkstruct.Struct:
		// Struct entries are sorted by name. A list or dict in a field
		// can refer back to a parent even though the struct is immutable.
		if slices.Contains(e.stack, v) {
			return fmt.Errorf("cyclic message")
		}
		e.stack = append(e.stack, v)
		for name, field := range v.Entries() {
			if err := e.field(indent, name, field); err != nil {
				return fmt.Errorf("in struct field .%s: %w", name, err)
			}
		}
		e.stack = e.stack[:len(e.stack)-1]
	case constraintInfo:
		return e.platform(indent, v.platformFields)
	case platformValue: // no public data fields
	default:
		return fmt.Errorf("got %s, want struct", x.Type())
	}
	return nil
}

func (e *textEncoder) platform(indent string, f platformFields) error {
	if f.hasDefault == nil {
		return nil
	}
	return e.element(indent, "has_default_constraint_value", f.hasDefault)
}

// Only a message field can be repeated or a map. Map entries preserve
// insertion order, and each key and value must itself be a single element.
func (e *textEncoder) field(indent, name string, x starlark.Value) error {
	switch v := x.(type) {
	case starlark.NoneType:
		return nil
	case *starlark.List, starlark.Tuple:
		seq := v.(starlark.Indexable)
		for i := range seq.Len() {
			if err := e.element(indent, name, seq.Index(i)); err != nil {
				return fmt.Errorf("at %s index %d: %w", x.Type(), i, err)
			}
		}
	case *starlark.Dict:
		child := indent + "  "
		for k, val := range v.Entries() {
			switch k.(type) {
			case starlark.String, starlark.Int:
			default:
				return fmt.Errorf("invalid dict key: got %s, want int or string", k.Type())
			}
			e.WriteString(indent + name + " {\n")
			if err := e.element(child, "key", k); err != nil {
				return err
			}
			if err := e.element(child, "value", val); err != nil {
				return fmt.Errorf("in value for dict key %s: %w", k, err)
			}
			e.WriteString(indent + "}\n")
		}
	default:
		return e.element(indent, name, x)
	}
	return nil
}

// Bazel escapes only these three characters, unlike strconv.Quote.
var textEscapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func (e *textEncoder) element(indent, name string, x starlark.Value) error {
	e.WriteString(indent)
	e.WriteString(name)
	switch v := x.(type) {
	case *starlarkstruct.Struct, constraintInfo, platformValue:
		e.WriteString(" {\n")
		if err := e.message(indent+"  ", v); err != nil {
			return err
		}
		e.WriteString(indent + "}")
	case starlark.String:
		e.WriteString(`: "`)
		textEscapes.WriteString(&e.Builder, string(v))
		e.WriteByte('"')
	case starlark.Bool:
		e.WriteString(": " + strconv.FormatBool(bool(v)))
	case starlark.Int:
		e.WriteString(": " + v.String())
	case starlark.Float:
		e.WriteString(": ")
		// Bazel switches to scientific notation at 1e17, Go at 1e6.
		if a := math.Abs(float64(v)); a >= 1e6 && a < 1e17 {
			s := strconv.FormatFloat(float64(v), 'f', -1, 64)
			e.WriteString(s)
			if !strings.Contains(s, ".") {
				e.WriteString(".0")
			}
		} else {
			e.WriteString(strings.TrimPrefix(v.String(), "+"))
		}
	default:
		return fmt.Errorf("got %s, want string, int, float, bool, or struct", x.Type())
	}
	e.WriteByte('\n')
	return nil
}
