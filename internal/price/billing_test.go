package price

import (
	"crypto/sha256"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xuanli27/octopus/internal/transformer/model"
)

func usePriceFixture(t *testing.T, body string) {
	t.Helper()
	models, err := parseCatalog([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	before := current.Swap(&catalog{models: models})
	t.Cleanup(func() { current.Store(before) })
}

func checkCharge(t *testing.T, got Charge, input, output float64) {
	t.Helper()
	if got.Model == "" || math.Abs(got.Input-input) > 1e-10 || math.Abs(got.Output-output) > 1e-10 {
		t.Fatalf("got %+v, want input %g output %g", got, input, output)
	}
}

func TestTierSelectionAndPricingInstant(t *testing.T) {
	usePriceFixture(t, `{
        "gpt-5.4":{"input_cost_per_token":1,"output_cost_per_token":2},
        "gpt-5.5":{"input_cost_per_token":1,"output_cost_per_token":2,"input_cost_per_token_priority":2},
        "gpt-6.2-sol":{"input_cost_per_token":1,"output_cost_per_token":2},
        "gpt-6-astra":{"input_cost_per_token":1,"output_cost_per_token":2},
        "gpt-6.1-sol":{"input_cost_per_token":1,"output_cost_per_token":2},
        "gpt-6.1-terra":{"input_cost_per_token":1,"output_cost_per_token":2},
        "alias":{"alias_of":"gpt-5.5"},
        "other":{"input_cost_per_token":1,"output_cost_per_token":2,"input_cost_per_token_priority":1.4}
    }`)
	cutoff := time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC)
	usage := &model.Usage{PromptTokens: 1, CompletionTokens: 1}
	for _, tc := range []struct {
		name, requested, observed, tier string
		input, output                   float64
	}{
		{"openai/gpt-5.4-2026-05-01", "priority", "", "fast", 2, 4},
		{"gpt-5.5", "fast", "priority", "fast", 2.5, 5},
		{"alias", "priority", "default", "standard", 1, 2},
		{"alias", "standard", "priority", "standard", 1, 2},
		{"gpt-5.5", "flex", "default", "flex", .5, 1},
		{"gpt-5.5", "fast", "flex", "flex", .5, 1},
		{"openai/gpt-6-openai-compact", "ultrafast", "", "ultrafast", 6, 12},
		{"gpt-6.1-sol-high", "ultrafast", "", "ultrafast", 6, 12},
		{"gpt-6.1-terra", "ultrafast", "", "ultrafast", 2, 4},
		{"gpt-6.2-sol", "ultra_fast", "unknown", "ultrafast", 6, 12},
		{"gpt-6.2-sol", "ultrafast", "fast", "fast", 2, 4},
		{"other", "priority", "", "fast", 1.4, 2},
	} {
		got := Calculate(tc.name, tc.requested, tc.observed, cutoff, usage)
		if got.Tier != tc.tier {
			t.Fatalf("%s tier %q, want %q", tc.name, got.Tier, tc.tier)
		}
		checkCharge(t, got, tc.input, tc.output)
	}
	before := Calculate("gpt-6.2-sol", "ultrafast", "", cutoff.Add(-time.Nanosecond), usage)
	checkCharge(t, before, 3, 6)
}

func TestContextAndCacheWriteBilling(t *testing.T) {
	usePriceFixture(t, `{
        "gpt-5.6":{"input_cost_per_token":1,"output_cost_per_token":2,"cache_read_input_token_cost":0.1,
          "cache_creation_input_token_cost":1.25,"cache_creation_input_token_cost_above_12hr":2.5,
          "input_cost_per_token_above_272k_tokens":2,"output_cost_per_token_above_272k_tokens":3},
        "claude-sonnet-4-6":{"input_cost_per_token":1,"output_cost_per_token":2,"cache_read_input_token_cost":0.1,
          "cache_creation_input_token_cost":1.25,"cache_creation_input_token_cost_above_1hr":2},
        "grok-4.7":{"input_cost_per_token":2,"output_cost_per_token":6,"cache_read_input_token_cost":0.5,
          "input_cost_per_token_above_200k_tokens":4,"output_cost_per_token_above_200k_tokens":12,"litellm_provider":"xai"}
    }`)
	at := time.Now()
	short, long := int64(6), int64(4)
	usage := &model.Usage{PromptTokens: 272000, CompletionTokens: 3, PromptTokensDetails: &model.PromptTokensDetails{
		CachedTokens: 100, WriteCachedTokens: 10, CacheWriteDetails: &model.CacheWriteDetails{Short: &short, Long: &long},
	}}
	got := Calculate("gpt-5.6", "fast", "", at, usage)
	checkCharge(t, got, (271890+10+6*1.25+4*2.5)*2, 3*2*2)
	if got.LongContext {
		t.Fatal("unexpected long-context pricing at the exact boundary")
	}
	usage.PromptTokens++
	got = Calculate("gpt-5.6", "fast", "", at, usage)
	checkCharge(t, got, (271891+10+6*1.25+4*2.5)*2*2, 3*2*2*1.5)
	if !got.LongContext {
		t.Fatal("cached tokens must count toward the context threshold")
	}
	long = 9
	checkCharge(t, Calculate("gpt-5.6", "", "", at, usage), (271891+10+10*1.25)*2, 9)
	anthropic := &model.Usage{PromptTokens: 10, CacheReadInputTokens: 10, CacheCreationInputTokens: 8, CacheCreation1hInputTokens: 3}
	checkCharge(t, Calculate("claude-sonnet-4.6", "", "", at, anthropic), 10+1+5*1.25+3*2, 0)
	anthropic.CacheCreation5mInputTokens = 9
	checkCharge(t, Calculate("claude-sonnet-4.6", "", "", at, anthropic), 10+1+6*1.25+2*2, 0)
	checkCharge(t, Calculate("grok-4.7-build-fast", "", "", at, &model.Usage{PromptTokens: 200000, CompletionTokens: 1}), 200000*6, 18)
}

func TestDeepSeekWeekdayPeakInBeijing(t *testing.T) {
	usePriceFixture(t, `{"deepseek-flash":{"input_cost_per_token":2,"output_cost_per_token":4,
        "off_peak_pricing":{"input_cost_per_token":1,"output_cost_per_token":2}}}`)
	usage := &model.Usage{PromptTokens: 1, CompletionTokens: 1}
	monday := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	for _, h := range []int{-1, 0, 2, 3, 4, 5, 8, 9, 24 * 5} {
		rate := 1.0
		if h == 0 || h == 2 || h == 5 || h == 8 {
			rate = 2
		}
		checkCharge(t, Calculate("deepseek-chat", "", "", monday.Add(time.Duration(h)*time.Hour), usage), rate, 2*rate)
	}
}

func TestPriceRefreshIntegrityAndRestart(t *testing.T) {
	before := current.Swap(nil)
	t.Cleanup(func() { current.Store(before) })
	if len(offline().models) < 100 || lookup("gpt-5.4") == nil {
		t.Fatal("missing embedded fallback")
	}
	path := filepath.Join(t.TempDir(), "nested", "prices")
	var downloads atomic.Int32
	var corrupt atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prices.sha256":
			if corrupt.Load() {
				fmt.Fprint(w, strings.Repeat("0", 64))
			} else {
				fmt.Fprintf(w, "%x  prices.json\n", sha256.Sum256(embedded))
			}
		case "/prices.json":
			downloads.Add(1)
			_, _ = w.Write(embedded)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	check := func() error { return refresh(t.Context(), srv.Client(), srv.URL+"/prices", path) }
	if err := check(); err != nil {
		t.Fatal(err)
	}
	good := current.Load()
	if err := check(); err != nil || downloads.Load() != 1 {
		t.Fatalf("unchanged digest triggered download: %d, %v", downloads.Load(), err)
	}
	corrupt.Store(true)
	if err := check(); err == nil || current.Load() != good {
		t.Fatal("corrupt price update replaced working prices")
	}
	current.Store(nil)
	loadCached(path)
	if current.Load() == nil || current.Load().digest != good.digest {
		t.Fatal("could not restore verified price cache")
	}
	if err := os.WriteFile(path, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	current.Store(nil)
	loadCached(path)
	if current.Load() != nil || lookup("gpt-5.4") == nil {
		t.Fatal("corrupt cache should fall back to embedded prices")
	}
	if _, err := parseCatalog([]byte(`{"bad":{"input_cost_per_token":-1}}`)); err == nil {
		t.Fatal("negative price accepted")
	}
}
