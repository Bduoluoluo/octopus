package relay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

const (
	compactKeyFile           = "data/compact.key"
	compactEnvelopeNamespace = "octopus.compact."
	compactEnvelopePrefix    = compactEnvelopeNamespace + "v1."
)

// Keep the dedicated key in the persistent data volume, outside the settings
// API. Replicas must share it. Publish the complete file without overwriting
// another process's key if two instances start summarizing at the same time.
func createCompactKey() error {
	if err := os.MkdirAll("data", 0700); err != nil {
		return err
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return err
	}
	file, err := os.CreateTemp("data", ".compact-key-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(key[:]); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Link(file.Name(), compactKeyFile); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func compactCipher(create bool) (cipher.AEAD, error) {
	key, err := os.ReadFile(compactKeyFile)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := createCompactKey(); err != nil {
			return nil, err
		}
		key, err = os.ReadFile(compactKeyFile)
	}
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("invalid Octopus compaction key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Bind the checkpoint to the public model and access key, not to a particular
// upstream. The same conversation can move to a different channel on retry.
func compactScope(apiKeyID int, model string) []byte {
	return fmt.Appendf(nil, "%s%d:%s", compactEnvelopePrefix, apiKeyID, model)
}

func sealCompactSummary(apiKeyID int, model, summary string) (string, error) {
	if strings.TrimSpace(summary) == "" {
		return "", errors.New("cannot seal an empty compaction summary")
	}
	aead, err := compactCipher(true)
	if err != nil {
		return "", fmt.Errorf("load Octopus compaction key: %w", err)
	}
	sealed := aead.Seal(nil, nil, []byte(summary), compactScope(apiKeyID, model))
	return compactEnvelopePrefix + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Only inspect top-level Responses input items. In particular, do not rewrite
// native checkpoints or strings that merely mention a token in a tool result.
func restoreCompactInput(body []byte, apiKeyID int, model string) ([]byte, error) {
	if !mayContainCompactEnvelope(body) {
		return body, nil
	}
	var request map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil {
		return body, nil
	}
	changed, err := restoreCompactFields(request, apiKeyID, model)
	if err != nil {
		return nil, err
	}
	if !changed {
		return body, nil
	}
	return json.Marshal(request)
}

func mayContainCompactEnvelope(data []byte) bool {
	return bytes.Contains(data, []byte(compactEnvelopeNamespace)) || bytes.Contains(data, []byte(`\u`))
}

// WebSocket callers already have a decoded event. Apply all changes together
// before resolving continuation state, and leave it intact on any failure.
func restoreCompactFields(request map[string]json.RawMessage, apiKeyID int, model string) (bool, error) {
	var input []json.RawMessage
	if !mayContainCompactEnvelope(request["input"]) || json.Unmarshal(request["input"], &input) != nil {
		return false, nil
	}
	var aead cipher.AEAD
	for i, raw := range input {
		var item struct {
			Type             string `json:"type"`
			EncryptedContent string `json:"encrypted_content"`
		}
		if json.Unmarshal(raw, &item) != nil || (item.Type != "compaction" && item.Type != "compaction_summary") ||
			!strings.HasPrefix(item.EncryptedContent, compactEnvelopeNamespace) {
			continue
		}
		token, ok := strings.CutPrefix(item.EncryptedContent, compactEnvelopePrefix)
		if !ok {
			return false, errors.New("unsupported Octopus compaction version")
		}
		sealed, err := base64.RawURLEncoding.Strict().DecodeString(token)
		if err != nil {
			return false, errors.New("invalid Octopus compaction token")
		}
		if aead == nil {
			aead, err = compactCipher(false)
			if err != nil {
				return false, fmt.Errorf("load Octopus compaction key: %w", err)
			}
		}
		summary, err := aead.Open(nil, nil, sealed, compactScope(apiKeyID, model))
		if err != nil {
			return false, errors.New("invalid Octopus compaction token for this access key or model")
		}
		input[i], err = json.Marshal(map[string]any{
			"type": "message", "role": "assistant", "status": "completed",
			"content": []map[string]any{{
				"type": "output_text", "text": string(summary), "annotations": []string{},
			}},
		})
		if err != nil {
			return false, err
		}
	}
	if aead == nil {
		return false, nil
	}
	restored, err := json.Marshal(input)
	if err != nil {
		return false, err
	}
	// The checkpoint replaces the previous window. Its response ID belongs
	// to the gateway, and replaying the old chain would duplicate history.
	delete(request, "previous_response_id")
	request["input"] = restored
	return true, nil
}
