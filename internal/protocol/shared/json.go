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
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(body) {
		return nil, ErrInvalidRequest
	}
	replacement, err := json.Marshal(strings.TrimSpace(modelName))
	if err != nil {
		return nil, err
	}
	// The body is already valid JSON. Locate field boundaries without
	// decoding an entire messages/input array into a second buffer.
	var output []byte
	last, depth := 0, 0
	found := false
	valueStart := -1
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '"':
			start := i
			i++
			for body[i] != '"' {
				if body[i] == '\\' {
					i++
				}
				i++
			}
			if depth != 1 || valueStart >= 0 {
				continue
			}
			key := body[start : i+1]
			if !bytes.Equal(key, []byte(`"model"`)) {
				if !bytes.Contains(key, []byte(`\u`)) {
					continue
				}
				var decoded string
				if json.Unmarshal(key, &decoded) != nil || decoded != "model" {
					continue
				}
			}
			rest := bytes.TrimLeft(body[i+1:], " \t\r\n")
			if len(rest) > 0 && rest[0] == ':' {
				valueStart = len(body) - len(bytes.TrimLeft(rest[1:], " \t\r\n"))
				found = true
			}
		case '[', '{':
			depth++
		case ']', '}', ',':
			if depth == 1 && valueStart >= 0 {
				end := valueStart + len(bytes.TrimRight(body[valueStart:i], " \t\r\n"))
				if !bytes.Equal(body[valueStart:end], replacement) {
					if output == nil {
						output = make([]byte, 0, len(body)+len(replacement))
					}
					output = append(output, body[last:valueStart]...)
					output = append(output, replacement...)
					last = end
				}
				valueStart = -1
			}
			if body[i] != ',' {
				depth--
			}
		}
	}
	if !found {
		end := len(bytes.TrimRight(body, " \t\r\n")) - 1
		output = append(output, body[:end]...)
		if len(bytes.TrimSpace(trimmed[1:len(trimmed)-1])) != 0 {
			output = append(output, ',')
		}
		output = append(output, `"model":`...)
		output = append(output, replacement...)
		last = end
	}
	if output == nil {
		return body, nil
	}
	return append(output, body[last:]...), nil
}
