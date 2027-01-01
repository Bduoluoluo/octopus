package price

import (
	"math"
	"strings"
	"time"

	"github.com/xuanli27/octopus/internal/transformer/model"
)

// Charge describes the charges for one attempt, at its original start time.
type Charge struct {
	Model         string
	Tier          string
	LongContext   bool
	Input, Output float64
}

// CodexSearch matches Sub2API's default for an alpha/search request
// ($10 per 1,000 calls), independent of the chat model and service tier.
func CodexSearch() Charge {
	return Charge{Model: "web_search", Tier: "per_call", Output: 0.01}
}

func normalizeTier(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "fast", "priority":
		return "fast"
	case "ultrafast", "ultra_fast", "ultra-fast":
		return "ultrafast"
	case "flex":
		return "flex"
	case "auto", "scale", "default", "standard":
		return "standard"
	}
	return ""
}

func billedTier(requested, observed string) string {
	tier := normalizeTier(requested)
	if tier == "" {
		tier = "standard"
	}
	// An upstream report may confirm a downgrade, but cannot impose an
	// unrequested premium. Missing and unfamiliar reports do not change it.
	switch normalizeTier(observed) {
	case "flex":
		return "flex"
	case "standard":
		if tier != "flex" {
			return "standard"
		}
	case "fast":
		if tier == "ultrafast" {
			return "fast"
		}
	}
	return tier
}

func (p *modelPrice) ratesAt(tier string, at time.Time) rates {
	family := strings.TrimSuffix(strings.TrimSuffix(p.name, "-healthcare"), "-law")
	base := p.standard
	// The mirrored DeepSeek V4 prices are peak prices. Peak windows are
	// weekdays 09:00–12:00 and 14:00–18:00 in Beijing.
	if strings.HasPrefix(family, "deepseek-") {
		local := at.UTC().Add(8 * time.Hour)
		h := local.Hour()
		peak := local.Weekday() != time.Saturday && local.Weekday() != time.Sunday && ((h >= 9 && h < 12) || (h >= 14 && h < 18))
		if !peak {
			if p.offPeak != nil {
				base = *p.offPeak
			} else {
				base = base.scaled(0.5)
			}
		}
		switch tier {
		case "fast", "ultrafast":
			return base.scaled(2)
		case "flex":
			return base.scaled(0.5)
		}
		return base
	}
	switch tier {
	case "fast":
		switch family {
		case "gpt-5.5":
			return base.scaled(2.5)
		case "gpt-5.4", "gpt-5.6", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna",
			"gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-6.1-sol", "gpt-6.1-terra",
			"gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra", "claude-opus-5-5":
			return base.scaled(2)
		}
		return p.priority
	case "ultrafast":
		switch family {
		case "gpt-6.2-sol", "gpt-6.2-astra":
			if at.Before(time.Date(2027, time.March, 1, 8, 0, 0, 0, time.UTC)) {
				return base.scaled(3)
			}
			return base.scaled(6)
		case "gpt-6-astra", "gpt-6.1-sol":
			return base.scaled(6)
		}
		return p.ultra
	case "flex":
		return p.flex
	}
	return base
}

// Calculate selects a single service tier, then applies any context threshold
// to the whole input (including caches) and output at their respective rates.
func Calculate(modelName, requested, observed string, at time.Time, u *model.Usage) Charge {
	result := Charge{Tier: billedTier(requested, observed)}
	p := lookup(modelName)
	if p == nil || u == nil {
		return result
	}
	result.Model = p.name
	if at.IsZero() {
		at = time.Now()
	}
	r := p.ratesAt(result.Tier, at)
	input := max(u.BillableNonCachedInput(), 0)
	read := max(u.BillableCacheReadInput(), 0)
	write := max(u.BillableCacheWriteInput(), 0)
	output := max(u.CompletionTokens, 0)
	contextSize := input + read + write
	if p.threshold > 0 && (contextSize > p.threshold || (p.inclusive && contextSize == p.threshold)) {
		result.LongContext = true
		r.input *= max(p.longInput, 1)
		r.read *= max(p.longRead, 1)
		r.write *= max(p.longInput, 1)
		r.write1h *= max(p.longInput, 1)
		r.write12h *= max(p.longInput, 1)
		r.output *= max(p.longOutput, 1)
	}
	var imageInput, imageOutput int64
	if details := u.PromptTokensDetails; details != nil && r.imageInput > 0 {
		imageInput = min(max(details.ImageTokens, 0), input)
	}
	if details := u.CompletionTokensDetails; details != nil && r.imageOutput > 0 {
		imageOutput = min(max(details.ImageTokens, 0), output)
	}
	// TTL buckets subdivide aggregate writes. Never charge both the
	// aggregate and the same writes a second time.
	var longWrites int64
	var longRate float64
	if r.write1h > 0 && u.CacheCreation1hInputTokens > 0 {
		longWrites = min(write, u.CacheCreation1hInputTokens)
		shortWrites := max(u.CacheCreation5mInputTokens, 0)
		if shortWrites > write-longWrites {
			// Conflicting Anthropic buckets are prorated to the reported total.
			shortFraction := float64(shortWrites) / (float64(shortWrites) + float64(u.CacheCreation1hInputTokens))
			longWrites = max(0, write-int64(math.Round(float64(write)*shortFraction)))
		}
		longRate = r.write1h
	} else if details := u.PromptTokensDetails; details != nil && r.write12h > 0 {
		if ttl := details.CacheWriteDetails; ttl != nil && ttl.Short != nil && ttl.Long != nil &&
			*ttl.Short >= 0 && *ttl.Long >= 0 && *ttl.Long == write-*ttl.Short {
			longWrites = *ttl.Long
			longRate = r.write12h
		}
	}
	result.Input = float64(input-imageInput)*r.input + float64(imageInput)*r.imageInput +
		float64(read)*r.read + float64(write-longWrites)*r.write + float64(longWrites)*longRate
	result.Output = float64(output-imageOutput)*r.output + float64(imageOutput)*r.imageOutput
	return result
}
