package cheapest

import (
	"encoding/json"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strings"
)

type Restrictions struct {
	Only       []string               `json:"only"`
	Ignore     []string               `json:"ignore"`
	Quant      []string               `json:"quantizations"`
	Caps       map[string]json.Number `json:"max_price"`
	Collection string                 `json:"data_collection"`
	ZDR        *bool                  `json:"zdr"`
	Fallback   *bool                  `json:"allow_fallbacks"`
	Require    *bool                  `json:"require_parameters"`
}
type Rule struct {
	Provider        Restrictions
	Tier            string
	Spend           string // USD per request
	Single          bool
	Context, Output int
}
type Work struct {
	// Server accounting/tokenizer bounds and optional trusted forecast.
	Input, ExpectedOutput, Read, Write int
}
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type Function struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}
type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}
type Params struct {
	Max   int    `json:"max_completion_tokens"`
	Tier  string `json:"service_tier"`
	Tools []Tool `json:"tools"`
}
type Chat struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Params
	Provider Restrictions `json:"provider"`
	Stream   bool         `json:"stream"`
}
type Price struct{ Slug, ExpectedUSD, BoundUSD string }
type Decision struct {
	ID               string
	AgeSeconds       int64
	Selected         []Price
	Excluded         map[string]int
	Attempts         int
	ReportedProvider string
	Outcome          string
}
type selection struct {
	Decision
	provider map[string]any
	tier     string
}

var qualified = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,80}/[a-z0-9][a-z0-9._-]{0,100}$")
var decimal = regexp.MustCompile("^(0|[1-9][0-9]{0,11})([.][0-9]{1,12})?$")
var categories = []string{"prompt", "completion", "input_cache_read", "input_cache_write", "request"}

func money(s string) *big.Rat {
	if !decimal.MatchString(s) {
		return nil
	}
	r, _ := new(big.Rat).SetString(s)
	return r
}
func times(x *big.Rat, n int) *big.Rat { return new(big.Rat).Mul(x, big.NewRat(int64(n), 1000000)) }
func costs(r map[string]*big.Rat, w Work, out int) (*big.Rat, *big.Rat) {
	// Read replaces fresh. Write surcharge is additive. Assume no hits by
	// default and bound every input token at the larger of read or fresh+write.
	fresh, read, write := r["prompt"], r["input_cache_read"], r["input_cache_write"]
	exp := times(fresh, w.Input-w.Read)
	exp.Add(exp, times(read, w.Read))
	exp.Add(exp, times(write, w.Write))
	exp.Add(exp, times(r["completion"], w.ExpectedOutput))
	exp.Add(exp, r["request"])
	worst := new(big.Rat).Add(fresh, write)
	if worst.Cmp(read) < 0 {
		worst = read
	}
	bound := times(worst, w.Input)
	bound.Add(bound, times(r["completion"], out))
	bound.Add(bound, r["request"])
	return exp, bound
}

type effective struct {
	rules []Rule
	caps  map[string]json.Number
	tier  string
	n     int
	spend *big.Rat
}

func intersect(rules []Rule, n int, context, out int) (effective, error) {
	e := effective{rules: rules, caps: map[string]json.Number{}, n: n}
	for _, r := range rules {
		p := r.Provider
		if p.Collection != "" && p.Collection != "deny" && p.Collection != "allow" || r.Context < 0 || r.Output < 0 || r.Context > 0 && context > r.Context || r.Output > 0 && out > r.Output {
			return e, denied
		}
		for _, list := range [][]string{p.Only, p.Quant} {
			if list != nil && len(list) == 0 {
				return e, denied
			}
		}
		for _, list := range [][]string{p.Only, p.Ignore} {
			for _, v := range list {
				if !ident.MatchString(v) && !qualified.MatchString(v) {
					return e, denied
				}
			}
		}
		for _, v := range p.Quant {
			if !ident.MatchString(v) {
				return e, denied
			}
		}
		if r.Single || p.Fallback != nil && !*p.Fallback {
			e.n = 1
		}
		if r.Tier != "" {
			if !slices.Contains([]string{"default", "priority", "flex"}, r.Tier) || e.tier != "" && e.tier != r.Tier {
				return e, denied
			}
			e.tier = r.Tier
		}
		if r.Spend != "" {
			m := money(r.Spend)
			if m == nil {
				return e, denied
			}
			if e.spend == nil || m.Cmp(e.spend) < 0 {
				e.spend = m
			}
		}
		for k, v := range p.Caps {
			if !slices.Contains(categories, k) || money(v.String()) == nil {
				return e, denied
			}
			old, ok := e.caps[k]
			if !ok || money(v.String()).Cmp(money(old.String())) < 0 {
				e.caps[k] = v
			}
		}
	}
	if e.tier == "" {
		e.tier = "default"
	}
	return e, nil
}

type candidate struct {
	item             Endpoint
	exp, bound, rank *big.Rat
}

func cheaper(a, b candidate) bool {
	c := a.rank.Cmp(b.rank)
	return c < 0 || c == 0 && a.item.Slug < b.item.Slug
}
func (e effective) evaluate(x Endpoint, q Chat, w Work) (candidate, string) {
	c := candidate{item: x}
	if x.Exact == nil || !*x.Exact || (!(x.Slug == x.Provider && slices.Contains(registered[q.Model].UnknownQuant, x.Slug)) && (!qualified.MatchString(x.Slug) || !strings.HasPrefix(x.Slug, x.Provider+"/"))) || !ident.MatchString(x.Provider) || !ident.MatchString(x.ID) || !ident.MatchString(x.Quantization) || x.Visibility != "public" || x.Status == nil || *x.Status != 0 || x.Tier != e.tier {
		return c, "identity/status/tier"
	}
	if x.ZDR == nil || !*x.ZDR || x.SafetyRetention == nil || (*x.SafetyRetention && q.Model != AlternateModel) || x.Collection == nil || *x.Collection || x.ExtraFees == nil || *x.ExtraFees {
		return c, "privacy/fees"
	}
	if x.PromptMax != nil && w.Input > *x.PromptMax || x.Context < w.Input+q.Max || x.Output < q.Max || !slices.Contains(x.Parameters, "max_completion_tokens") || len(q.Tools) > 0 && !slices.Contains(x.Parameters, "tools") || e.tier != "default" && !slices.Contains(x.Parameters, "service_tier") {
		return c, "capability"
	}
	matches := func(a []string) bool { return slices.Contains(a, x.Provider) || slices.Contains(a, x.Slug) }
	for _, r := range e.rules {
		p := r.Provider
		if p.Only != nil && !matches(p.Only) || matches(p.Ignore) || p.Quant != nil && !slices.Contains(p.Quant, x.Quantization) {
			return c, "scope"
		}
	}
	rates := map[string]*big.Rat{}
	if len(x.Rates) != len(categories) {
		return c, "unknown price"
	}
	for _, k := range categories {
		m := money(x.Rates[k])
		if m == nil {
			return c, "unknown price"
		}
		if v, ok := e.caps[k]; ok && m.Cmp(money(v.String())) > 0 {
			return c, "price ceiling"
		}
		rates[k] = m
	}
	c.exp, c.bound = costs(rates, w, q.Max)
	// Keep the original equal-token ranking unless this model opts into workload pricing.
	c.rank = new(big.Rat).Add(rates["prompt"], rates["completion"])
	if registered[q.Model].RequestCost {
		c.rank = c.exp
	}
	if e.spend != nil && c.bound.Cmp(e.spend) > 0 {
		return c, "spend"
	}
	return c, ""
}
func pick(s Snapshot, q Chat, w Work, rules []Rule, n int) (selection, error) {
	d := selection{Decision: Decision{Excluded: map[string]int{}}}
	if w.Input < 1 || w.Input > 100000000 || q.Max < 1 || q.Max > 100000000 || w.Read < 0 || w.Write < 0 || w.Read > w.Input || w.Write > w.Input-w.Read || w.ExpectedOutput < 0 || w.ExpectedOutput > q.Max || n < 1 || n > 3 {
		return d, denied
	}
	if w.ExpectedOutput == 0 {
		w.ExpectedOutput = q.Max
	}
	e, err := intersect(append(slices.Clone(rules), Rule{Provider: q.Provider, Tier: q.Tier}), n, w.Input+q.Max, q.Max)
	if err != nil {
		return d, err
	}
	slugs, ids := map[string]int{}, map[string]int{}
	for _, x := range s.Endpoints {
		base, _, _ := strings.Cut(strings.ToLower(x.Slug), ":")
		slugs[base]++
		// A provider or variant prefix can also match its region and tier siblings.
		for prefix := base; strings.Contains(prefix, "/"); {
			prefix = prefix[:strings.LastIndex(prefix, "/")]
			slugs[prefix]++
		}
		ids[strings.ToLower(x.ID)]++
	}
	best := map[string]candidate{}
	for _, x := range s.Endpoints {
		if ids[x.ID] != 1 || slugs[x.Slug] != 1 {
			d.Excluded["ambiguous"]++
			continue
		}
		c, reason := e.evaluate(x, q, w)
		if reason != "" {
			d.Excluded[reason]++
			continue
		}
		old, ok := best[x.Provider]
		if ok {
			d.Excluded["variant"]++
		}
		if !ok || cheaper(c, old) {
			best[x.Provider] = c
		}
	}
	var all []candidate
	for _, a := range best {
		all = append(all, a)
	}
	sort.Slice(all, func(i, j int) bool { return cheaper(all[i], all[j]) })
	if len(all) == 0 {
		return d, denied
	}
	if len(all) > e.n {
		d.Excluded["rank"] = len(all) - e.n
		all = all[:e.n]
	}
	var names, quant []string
	for _, a := range all {
		names = append(names, a.item.Slug)
		if !slices.Contains(quant, a.item.Quantization) {
			quant = append(quant, a.item.Quantization)
		}
		d.Selected = append(d.Selected, Price{a.item.Slug, a.exp.FloatString(18), a.bound.FloatString(18)})
	}
	d.provider = map[string]any{"only": names, "order": names, "allow_fallbacks": false, "require_parameters": true, "data_collection": "deny", "zdr": true, "quantizations": quant}
	if slices.Contains(quant, "unknown") {
		delete(d.provider, "quantizations")
	}
	if len(e.caps) > 0 {
		wire := map[string]json.Number{}
		for k, v := range e.caps {
			if k == "prompt" || k == "completion" || k == "request" {
				wire[k] = v
			}
		}
		if len(wire) > 0 {
			d.provider["max_price"] = wire
		}
	}
	d.tier = e.tier
	return d, nil
}
