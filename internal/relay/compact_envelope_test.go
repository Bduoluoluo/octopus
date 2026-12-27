package relay

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCompactEnvelopeRoundTrip(t *testing.T) {
	t.Chdir(t.TempDir())
	const summary = "Conversation summary:\n星期二在 57 号房间。"
	token, err := sealCompactSummary(42, "demo", summary)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(token, compactEnvelopePrefix))
	require.NotContains(t, token, "星期二")
	second, err := sealCompactSummary(42, "demo", summary)
	require.NoError(t, err)
	require.NotEqual(t, token, second)

	body := fmt.Sprintf(`{
		"type":"response.create","model":"demo","previous_response_id":"resp_old",
		"input":[
			{"type":"compaction","encrypted_content":%q},
			{"type":"compaction","id":"cmp_native","encrypted_content":"native"},
			{"type":"compaction_summary","encrypted_content":%q},
			{"role":"user","content":"What room?"}
		],
		"extra":{"sequence":9007199254740993}
	}`, token, second)
	got, err := restoreCompactInput([]byte(body), 42, "demo")
	require.NoError(t, err)
	require.Contains(t, string(got), "9007199254740993")
	require.JSONEq(t, `{
		"type":"response.create","model":"demo",
		"input":[
			{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Conversation summary:\n星期二在 57 号房间。","annotations":[]}]},
			{"type":"compaction","id":"cmp_native","encrypted_content":"native"},
			{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Conversation summary:\n星期二在 57 号房间。","annotations":[]}]},
			{"role":"user","content":"What room?"}
		],
		"extra":{"sequence":9007199254740993}
	}`, string(got))
}

func TestCompactEnvelopeIgnoresUnrelatedRequests(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, body := range []string{
		`{"input":"octopus.compact.v1.example"}`,
		`{ "previous_response_id":"resp_native", "input":[{"type":"compaction","encrypted_content":"native"}] }`,
		`{"input":[{"type":"reasoning","encrypted_content":"octopus.compact.v1.example"}]}`,
		`{"input":[{"type":"function_call_output","output":[{"type":"compaction","encrypted_content":"octopus.compact.v1.example"}]}]}`,
	} {
		got, err := restoreCompactInput([]byte(body), 42, "demo")
		require.NoError(t, err)
		require.Equal(t, body, string(got))
	}
	_, err := os.Stat(compactKeyFile)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestCompactEnvelopeRejectsInvalidOrUnrelatedTokens(t *testing.T) {
	t.Chdir(t.TempDir())
	token, err := sealCompactSummary(42, "demo", "private context")
	require.NoError(t, err)
	restore := func(value string, key int, model string) error {
		body := fmt.Sprintf(`{"input":[{"type":"compaction","encrypted_content":%q}]}`, value)
		_, err := restoreCompactInput([]byte(body), key, model)
		return err
	}
	require.Error(t, restore(token, 43, "demo"))
	require.Error(t, restore(token, 42, "other"))
	require.Error(t, restore(token[:len(token)-4], 42, "demo"))
	require.Error(t, restore(compactEnvelopePrefix+"!", 42, "demo"))
	require.Error(t, restore(strings.Replace(token, ".v1.", ".v2.", 1), 42, "demo"))
	require.NoError(t, os.Remove(compactKeyFile))
	require.Error(t, restore(token, 42, "demo"))
	_, err = os.Stat(compactKeyFile)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(compactKeyFile, bytes.Repeat([]byte{'x'}, 32), 0600))
	require.Error(t, restore(token, 42, "demo"))
	require.NoError(t, os.WriteFile(compactKeyFile, []byte("broken"), 0600))
	_, err = sealCompactSummary(42, "demo", "more context")
	require.Error(t, err)
}

func TestCompactEnvelopeConcurrentInitialization(t *testing.T) {
	t.Chdir(t.TempDir())
	var wg sync.WaitGroup
	var tokens [12]string
	for i := range tokens {
		wg.Go(func() {
			token, err := sealCompactSummary(42, "demo", "hello")
			if err != nil {
				t.Error(err)
			}
			tokens[i] = token
		})
	}
	wg.Wait()
	info, err := os.Stat(compactKeyFile)
	require.NoError(t, err)
	require.Equal(t, int64(32), info.Size())
	if runtime.GOOS != "windows" {
		require.Zero(t, info.Mode().Perm()&0077)
	}
	for _, token := range tokens {
		body := fmt.Sprintf(`{"input":[{"type":"compaction","encrypted_content":%q}]}`, token)
		got, err := restoreCompactInput([]byte(body), 42, "demo")
		require.NoError(t, err)
		require.Contains(t, string(got), "hello")
	}
}
