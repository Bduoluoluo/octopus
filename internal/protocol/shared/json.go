package shared

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
)

var ErrInvalidRequest = errors.New("invalid protocol request")

func To[Value any](data []byte) (Value, error) {
	var value Value
	err := json.Unmarshal(data, &value)
	return value, err
}

func IsNull(data []byte) bool {
	return bytes.Equal(bytes.TrimSpace(data), []byte("null"))
}

var fieldNames sync.Map // reflect.Type -> map[string]bool

// JSONFieldNames returns the read-only set of JSON tags for an internal wire
// struct. These shapes are fixed, while a stream can contain thousands of frames.
func JSONFieldNames(value any) map[string]bool {
	shape := reflect.TypeOf(value)
	if shape.Kind() == reflect.Pointer {
		shape = shape.Elem()
	}
	if cached, ok := fieldNames.Load(shape); ok {
		return cached.(map[string]bool)
	}
	names := make(map[string]bool, shape.NumField())
	for index := 0; index < shape.NumField(); index++ {
		name, _, _ := strings.Cut(shape.Field(index).Tag.Get("json"), ",")
		if name != "-" {
			names[name] = true
		}
	}
	fieldNames.Store(shape, names)
	return names
}

// RewriteRequestModel changes only top-level model values. Keep field order,
// whitespace, nested model names and large numbers intact for prompt caching.
func RewriteRequestModel(body []byte, modelName string) ([]byte, error) {
	if !json.Valid(body) {
		return nil, ErrInvalidRequest
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, ErrInvalidRequest
	}
	replacement, err := json.Marshal(strings.TrimSpace(modelName))
	if err != nil {
		return nil, err
	}
	var output []byte
	last := 0
	found := false
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if key != "model" {
			continue
		}
		found = true
		end := int(decoder.InputOffset())
		if !bytes.Equal(value, replacement) {
			if output == nil {
				output = make([]byte, 0, len(body)+len(replacement))
			}
			output = append(output, body[last:end-len(value)]...)
			output = append(output, replacement...)
			last = end
		}
		// Most requests specify model first. Only continue scanning if a
		// second top-level key (possibly escaped) could override the first.
		if !bytes.Contains(body[end:], []byte(`"model"`)) && !bytes.Contains(body[end:], []byte(`\u`)) {
			break
		}
	}
	if !found {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return nil, err
		}
		fields["model"] = replacement
		return json.Marshal(fields)
	}
	if output == nil {
		return body, nil
	}
	return append(output, body[last:]...), nil
}
