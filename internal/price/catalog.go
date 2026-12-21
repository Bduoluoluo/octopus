package price

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Published prices are always USD per token.
type rates struct {
	input, output, read, write, write1h, write12h float64
	imageInput, imageOutput                       float64
}

type modelPrice struct {
	name                            string
	standard                        rates
	offPeak                         *rates
	priority                        rates
	flex                            rates
	ultra                           rates
	threshold                       int64
	inclusive                       bool
	longInput, longOutput, longRead float64
}

func (r rates) scaled(factor float64) rates {
	return rates{
		input: r.input * factor, output: r.output * factor, read: r.read * factor, write: r.write * factor,
		write1h: r.write1h * factor, write12h: r.write12h * factor,
		imageInput: r.imageInput * factor, imageOutput: r.imageOutput * factor,
	}
}

var aboveTokens = regexp.MustCompile("^(input|output)_cost_per_token_above_([0-9]+)k_tokens$")

func parseCatalog(data []byte) (map[string]*modelPrice, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	models := make(map[string]*modelPrice, len(raw))
	aliases := make(map[string]string)
	for key, body := range raw {
		key = strings.ToLower(strings.TrimSpace(key))
		if key == "" || key == "sample_spec" {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return nil, fmt.Errorf("price entry %q: %w", key, err)
		}
		if alias, ok := fields["alias_of"]; ok {
			var target string
			if err := json.Unmarshal(alias, &target); err != nil {
				return nil, err
			}
			aliases[key] = strings.ToLower(strings.TrimSpace(target))
			continue
		}
		if len(fields["input_cost_per_token"]) == 0 && len(fields["output_cost_per_token"]) == 0 {
			continue
		}
		p, err := parseModel(key, fields)
		if err != nil {
			return nil, err
		}
		models[key] = p
	}
	for key, target := range aliases {
		for hops := 0; hops < len(aliases) && target != ""; hops++ {
			if p := models[target]; p != nil {
				models[key] = p
				break
			}
			target = aliases[target]
		}
	}
	// The mirror may list only Grok 4.7. Its separate Fast model has a
	// different context premium from a generic service_tier=fast request.
	if normal := models["grok-4.7"]; normal != nil && models["grok-4.7-fast"] == nil {
		fast := *normal
		fast.name = "grok-4.7-fast"
		fast.standard = normal.standard.scaled(2)
		fast.priority = fast.standard.scaled(2)
		fast.flex = fast.standard.scaled(0.5)
		fast.ultra = fast.priority
		fast.longInput, fast.longOutput, fast.longRead = 1.5, 1.5, 1.5
		models[fast.name] = &fast
	}
	return models, nil
}

func parseModel(name string, fields map[string]json.RawMessage) (*modelPrice, error) {
	var invalid string
	number := func(fields map[string]json.RawMessage, key string, fallback float64) float64 {
		raw, ok := fields[key]
		if !ok {
			return fallback
		}
		var n float64
		if string(raw) == "null" || json.Unmarshal(raw, &n) != nil || n < 0 || math.IsInf(n, 0) || math.IsNaN(n) {
			invalid = key
			return fallback
		}
		return n
	}
	readRates := func(fields map[string]json.RawMessage, suffix string, fallback rates) rates {
		return rates{
			input:       number(fields, "input_cost_per_token"+suffix, fallback.input),
			output:      number(fields, "output_cost_per_token"+suffix, fallback.output),
			read:        number(fields, "cache_read_input_token_cost"+suffix, fallback.read),
			write:       number(fields, "cache_creation_input_token_cost"+suffix, fallback.write),
			write1h:     number(fields, "cache_creation_input_token_cost_above_1hr"+suffix, fallback.write1h),
			write12h:    number(fields, "cache_creation_input_token_cost_above_12hr"+suffix, fallback.write12h),
			imageInput:  number(fields, "input_cost_per_image_token"+suffix, fallback.imageInput),
			imageOutput: number(fields, "output_cost_per_image_token"+suffix, fallback.imageOutput),
		}
	}
	p := &modelPrice{name: name}
	base := readRates(fields, "", rates{})
	if strings.HasPrefix(name, "gpt-5.6") || strings.HasPrefix(name, "gpt-6") {
		if fields["cache_creation_input_token_cost"] == nil {
			base.write = base.input * 1.25
		}
		if fields["cache_creation_input_token_cost_above_12hr"] == nil {
			base.write12h = base.input * 2.5
		}
	}
	p.standard = base
	if raw := fields["off_peak_pricing"]; raw != nil && strings.HasPrefix(name, "deepseek-") {
		var offPeak map[string]json.RawMessage
		if err := json.Unmarshal(raw, &offPeak); err != nil {
			return nil, fmt.Errorf("invalid off-peak prices for %s: %w", name, err)
		}
		discounted := readRates(offPeak, "", base.scaled(0.5))
		p.offPeak = &discounted
	}
	priority := readRates(fields, "_priority", rates{})
	if priority.input > 0 || priority.output > 0 || priority.read > 0 || priority.write > 0 {
		p.priority = readRates(fields, "_priority", base)
		if base.write > 0 && fields["cache_creation_input_token_cost_above_12hr_priority"] == nil {
			p.priority.write12h = base.write12h * p.priority.write / base.write
		}
	} else {
		p.priority = base.scaled(2)
	}
	p.flex = readRates(fields, "_flex", base.scaled(0.5))
	p.ultra = readRates(fields, "_ultrafast", base.scaled(2))
	p.threshold = int64(number(fields, "long_context_input_token_threshold", 0))
	p.inclusive = string(fields["long_context_threshold_inclusive"]) == "true" || string(fields["litellm_provider"]) == "\"xai\""
	if p.threshold == 0 {
		for key := range fields {
			match := aboveTokens.FindStringSubmatch(key)
			if match == nil {
				continue
			}
			n, err := strconv.ParseInt(match[2], 10, 32)
			if err == nil && n > 0 && (p.threshold == 0 || n*1000 < p.threshold) && number(fields, key, 0) > 0 {
				p.threshold = n * 1000
			}
		}
	}
	if p.threshold > 0 {
		suffix := fmt.Sprintf("_above_%dk_tokens", p.threshold/1000)
		ratio := func(field string, unit float64, fallback float64) float64 {
			if unit > 0 && fields[field+suffix] != nil {
				if value := number(fields, field+suffix, 0); value > 0 {
					return value / unit
				}
			}
			return fallback
		}
		p.longInput = number(fields, "long_context_input_cost_multiplier", ratio("input_cost_per_token", base.input, 1))
		p.longOutput = number(fields, "long_context_output_cost_multiplier", ratio("output_cost_per_token", base.output, 1))
		p.longRead = number(fields, "long_context_cache_read_cost_multiplier", ratio("cache_read_input_token_cost", base.read, p.longInput))
	}
	if invalid != "" {
		return nil, fmt.Errorf("invalid %s price field %s", name, invalid)
	}
	return p, nil
}

var versionSuffix = regexp.MustCompile("(-[0-9]{4}-?[0-9]{2}-?[0-9]{2}|-(minimal|low|medium|high|xhigh|max|thinking|openai-compact)|:latest)$")
var claudeVersion = regexp.MustCompile("^claude-(opus|sonnet|haiku)-([0-9]+)[.]([0-9]+)")
var claudeLegacy = regexp.MustCompile("^claude-([0-9]+)[.-]([0-9]+)-(opus|sonnet|haiku)")

func lookup(name string) *modelPrice {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return nil
	}
	active := current.Load()
	local := offline()
	find := func(key string) *modelPrice {
		if active != nil && active.models[key] != nil {
			return active.models[key]
		}
		return local.models[key]
	}
	if pos := strings.LastIndexByte(name, '/'); pos >= 0 {
		if p := find(name); p != nil {
			return p
		}
		name = name[pos+1:]
	}
	switch {
	case strings.HasPrefix(name, "deepseek-v4-pro"), name == "deepseek-pro-latest":
		name = "deepseek-v4-pro"
	case strings.HasPrefix(name, "deepseek-"):
		// The retired chat/reasoner endpoints follow the Flash card.
		if flash := find("deepseek-flash"); flash != nil {
			return flash
		}
	case name == "grok-4.7-build-fast":
		name = "grok-4.7-fast"
	}
	if strings.HasPrefix(name, "claude-") {
		name = claudeVersion.ReplaceAllString(name, "claude-$1-$2-$3")
		name = claudeLegacy.ReplaceAllString(name, "claude-$3-$1-$2")
	}
	for {
		if p := find(name); p != nil {
			return p
		}
		if name == "gpt-6" {
			return find("gpt-6-astra")
		}
		shorter := versionSuffix.ReplaceAllString(name, "")
		if shorter == name {
			break
		}
		name = shorter
	}
	return nil
}
