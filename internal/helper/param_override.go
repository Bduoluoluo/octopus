package helper

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/xuanli27/octopus/internal/protocol/shared"
)

// ApplyParamOverride merges a JSON-object override into an outbound JSON request body.
// Empty overrides, nil bodies, and non-object request bodies are ignored.
func ApplyParamOverride(request *http.Request, paramOverride *string) error {
	if request == nil || request.Body == nil || paramOverride == nil || strings.TrimSpace(*paramOverride) == "" {
		return nil
	}

	var override map[string]json.RawMessage
	if err := json.Unmarshal([]byte(*paramOverride), &override); err != nil || len(override) == 0 {
		return nil
	}
	body, err := shared.ReadBody(request.Body)
	if err != nil {
		return fmt.Errorf("failed to read request body: %w", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		shared.SetRequestBody(request, body)
		return nil
	}
	for key, value := range override {
		fields[key] = value
	}
	modified, err := json.Marshal(fields)
	if err != nil {
		shared.SetRequestBody(request, body)
		return fmt.Errorf("failed to marshal request body with param override: %w", err)
	}
	shared.SetRequestBody(request, modified)
	return nil
}
