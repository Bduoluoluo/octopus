package shared

import "testing"

func TestRewriteRequestModelPreservesOtherFields(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{ "input":[{"model":"nested","id":9007199254740993}], "model" : "client", "a": 2.30 }`,
			`{ "input":[{"model":"nested","id":9007199254740993}], "model" : "upstream", "a": 2.30 }`},
		{`{"model":"first","mo\u0064el":"last","input":"ok"}`,
			`{"model":"upstream","mo\u0064el":"upstream","input":"ok"}`},
		{`{"model":"upstream","input":"  keep  "}`, `{"model":"upstream","input":"  keep  "}`},
		{`{}`, `{"model":"upstream"}`},
		{`{"a":"model","quote":"a\\\"b}","items":[{}, {"model":"inner"}],"model" : null  }`,
			`{"a":"model","quote":"a\\\"b}","items":[{}, {"model":"inner"}],"model" : "upstream"  }`},
		{`{"model":{"a":[1,2]},"nested":{"model":"ok"},"model":"old"}`,
			`{"model":"upstream","nested":{"model":"ok"},"model":"upstream"}`},
		{`{"nested":{"model":"ok"},"id":9007199254740999}`, `{"nested":{"model":"ok"},"id":9007199254740999,"model":"upstream"}`},
	} {
		body := []byte(tc.body)
		got, err := RewriteRequestModel(body, "upstream")
		if err != nil || string(got) != tc.want || string(body) != tc.body {
			t.Fatalf("input %s: got %s, err=%v, want %s", tc.body, got, err, tc.want)
		}
	}
	for _, body := range []string{`null`, `[]`, `{"model":"client"}{}`} {
		if _, err := RewriteRequestModel([]byte(body), "upstream"); err == nil {
			t.Fatalf("accepted invalid request %s", body)
		}
	}
}
