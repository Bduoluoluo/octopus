package helper

import (
	"io"
	"testing"

	"github.com/xuanli27/octopus/internal/protocol/shared"
)

func TestParamOverridePreservesLargeNumbersAcrossRetries(t *testing.T) {
	override := `{"seed":9007199254740995}`
	for _, tc := range []struct{ body, want string }{
		{`{"id":9007199254740993,"seed":1}`, `{"id":9007199254740993,"seed":9007199254740995}`},
		{`null`, `null`},
	} {
		req, err := shared.NewJSONRequest(t.Context(), "https://example.test", []byte(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		if err := ApplyParamOverride(req, &override); err != nil {
			t.Fatal(err)
		}
		retry, err := req.GetBody()
		if err != nil {
			t.Fatal(err)
		}
		defer retry.Close()
		for _, reader := range []io.Reader{retry, req.Body} {
			body, err := io.ReadAll(reader)
			if err != nil || string(body) != tc.want || int64(len(body)) != req.ContentLength {
				t.Fatalf("payload=%q, length=%d, err=%v", body, req.ContentLength, err)
			}
		}
	}
}
