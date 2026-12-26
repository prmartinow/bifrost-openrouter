// Final hop on the authenticated operator relays. Caller limits are intersected and removed before serialization.
package cheapest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const AlternateModel = "example/alternate"
const DefaultModel = "example/standard"
const DedicatedModel = "example/dedicated"
const origin = "https://openrouter.ai/api/v1/"
const maxJSON = 12 << 20

type meta map[string]any

func document(b []byte) (meta, error) {
	if len(b) > maxJSON || !utf8.Valid(b) || !json.Valid(b) {
		return nil, denied
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if walk(d, 0, true) != nil {
		return nil, denied
	}
	d = json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var m meta
	if d.Decode(&m) != nil || m == nil {
		return nil, denied
	}
	return m, nil
}
func obj(x any) meta   { m, _ := x.(map[string]any); return m }
func str(x any) string { s, _ := x.(string); return s }
func num(x any) int {
	n, ok := x.(json.Number)
	if !ok {
		return -1
	}
	i, e := n.Int64()
	if e != nil || i < 0 || i > 100000000 {
		return -1
	}
	return int(i)
}
func rows(x any) []any { a, _ := x.([]any); return a }

type Config struct {
	model, canonical, route string
	output                  int
	spend                   string
}

func (c Config) scope() Scope {
	return Scope{c.model, c.route + "-account", c.route, "trusted-caller", "example-v1"}
}

// Standard text with implicit caching only. No explicit writes, plugins or
// breakpoints. Bill misses as fresh input. Refuse any additional write tariff.
// OpenRouter defines an unlisted per-request fee as zero.
func normalize(p meta) map[string]string {
	rates := map[string]string{"request": "0", "input_cache_write": "0"}
	for k, v := range p {
		if k == "discount" {
			// The listed rate already reflects the discount. Never discount it again.
			n, ok := v.(json.Number)
			r := money(n.String())
			if !ok || r == nil || r.Cmp(money("1")) > 0 {
				return nil
			}
			continue
		}
		if !slices.Contains(categories, k) {
			return nil
		}
		r := money(str(v))
		if r == nil {
			return nil
		}
		if k != "request" {
			r.Mul(r, money("1000000"))
		}
		rates[k] = r.FloatString(12)
	}
	return rates
}
func (c Config) snapshot(account, catalog, zdr meta, ts int64) (Snapshot, error) {
	snap := Snapshot{Scope: c.scope(), AsOf: ts, Complete: true, Endpoints: []Endpoint{}}
	visible := 0
	for _, a := range rows(account["data"]) {
		if obj(a)["id"] == c.model {
			if obj(a)["canonical_slug"] != c.canonical {
				return Snapshot{}, denied
			}
			visible++
		}
	}
	data := obj(catalog["data"])
	all := rows(data["endpoints"])
	private := rows(zdr["data"])
	if visible != 1 || data["id"] != c.model || all == nil || private == nil || len(all) > 4096 {
		return Snapshot{}, denied
	}
	clean := map[string][]meta{}
	for _, a := range private {
		r := obj(a)
		if r["model_id"] == c.model {
			tag := str(r["tag"])
			clean[tag] = append(clean[tag], r)
		}
	}
	for _, a := range all {
		r := obj(a)
		tag := str(r["tag"])
		if tag == "" || r["model_id"] != c.model {
			return Snapshot{}, denied
		}
		provider, _, _ := strings.Cut(tag, "/")
		ep := Endpoint{Slug: tag, Provider: provider, ID: strings.ReplaceAll(tag, "/", "-"), Visibility: "public", Quantization: str(r["quantization"]), Context: num(r["context_length"]), Output: num(r["max_completion_tokens"])}
		status := num(r["status"])
		ep.Status = &status
		if tier, ok := r["service_tier"]; ok && tier == nil {
			ep.Tier = "default"
		}
		if m := num(r["max_prompt_tokens"]); m >= 0 {
			ep.PromptMax = &m
		} else if x, ok := r["max_prompt_tokens"]; !ok || x != nil {
			ep.Context = 0
		}
		for _, v := range rows(r["supported_parameters"]) {
			ep.Parameters = append(ep.Parameters, str(v))
		}
		ep.Rates = normalize(obj(r["pricing"]))
		ep.Name = str(r["provider_name"])
		exact := r["supports_implicit_caching"] == true && ep.Name != "" && r["name"] == ep.Name+" | "+c.canonical && (ep.Quantization != "unknown" || slices.Contains(registered[c.model].UnknownQuant, tag))
		if c.model == AlternateModel {
			// Only reviewed standard Alpha and Bravo endpoints, including mixed retention metadata.
			exact = exact && ((tag == "alpha" && ep.Name == "Alpha") || (tag == "beta/global" && ep.Name == "Beta"))
			for _, alt := range all {
				k := strings.ToLower(str(obj(alt)["tag"]))
				if strings.HasPrefix(k, tag+"/") || strings.HasPrefix(k, tag+":") {
					exact = false
				}
			}
		}
		ep.Exact = &exact
		if list := clean[tag]; len(list) == 1 {
			z := list[0]
			retention, known := z["safety_retention"].(bool)
			same := known && (!retention || c.model == AlternateModel)
			for _, key := range []string{"provider_name", "name", "service_tier", "status", "pricing", "supports_implicit_caching", "quantization", "context_length", "max_completion_tokens", "supported_parameters"} {
				x, xok := r[key]
				y, yok := z[key]
				same = same && xok && yok && reflect.DeepEqual(x, y)
			}
			if same {
				yes, no := true, false
				ep.ZDR = &yes
				ep.SafetyRetention = &retention
				ep.Collection = &no
				ep.ExtraFees = &no
			}
		}
		snap.Endpoints = append(snap.Endpoints, ep)
	}
	return snap, nil
}

type feed struct {
	cfg    Config
	client *http.Client
	token  string
}

func (f feed) Read(ctx context.Context, s Scope) (Snapshot, error) {
	if f.cfg.scope() != s || f.token == "" {
		return Snapshot{}, denied
	}
	now := time.Now().Unix()
	var parts [3]meta
	for i, path := range []string{"models/user", "models/" + s.Model + "/endpoints", "endpoints/zdr"} {
		req, e := http.NewRequestWithContext(ctx, "GET", origin+path, nil)
		if e != nil {
			return Snapshot{}, denied
		}
		if i == 0 {
			req.Header.Set("Authorization", "Bearer "+f.token)
		}
		req.Header.Set("Cache-Control", "no-cache")
		res, e := f.client.Do(req)
		if e != nil {
			return Snapshot{}, denied
		}
		b, e := io.ReadAll(io.LimitReader(res.Body, maxJSON+1))
		res.Body.Close()
		if e != nil || res.StatusCode != 200 {
			return Snapshot{}, denied
		}
		parts[i], e = document(b)
		if e != nil {
			return Snapshot{}, denied
		}
	}
	return f.cfg.snapshot(parts[0], parts[1], parts[2], now)
}

type Gate struct {
	c     Config
	cache *cache
}

func NewGate(id string, client *http.Client, token string) (*Gate, error) {
	cfg, e := config(id)
	if e != nil || client == nil || token == "" {
		return nil, denied
	}
	h := &http.Client{Transport: client.Transport, Timeout: 7 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return denied }}
	r := feed{cfg, h, token}
	return &Gate{cfg, &cache{entries: map[Scope]*entry{}, reader: r, now: time.Now, ttl: 45 * time.Second, capacity: 1}}, nil
}

type Result struct {
	expected Config
	Wire     json.RawMessage
	Names    []string
	Audit    Decision
}

func (g *Gate) Route(ctx context.Context, body []byte) (Result, error) {
	if g == nil {
		return Result{}, denied
	}
	s, e := g.cache.get(ctx, g.c.scope())
	if e != nil {
		return Result{}, denied
	}
	return g.c.build(body, s)
}
func (c Config) build(body []byte, s Snapshot) (Result, error) {
	var out Result
	out.expected = c
	if len(body) > 24576 || s.Scope != c.scope() || !s.Complete || s.AsOf <= 0 || s.AsOf > time.Now().Unix() || time.Now().Unix()-s.AsOf >= 45 {
		return out, denied
	}
	m, e := document(body)
	if e != nil || m["model"] != c.model {
		return out, denied
	}
	for k := range m {
		if !slices.Contains([]string{"model", "max_tokens", "temperature", "messages", "stream", "routing_limits"}, k) {
			return out, denied
		}
	}
	if stream, ok := m["stream"]; ok && stream != false {
		return out, denied
	}
	msgs := rows(m["messages"])
	if len(msgs) < 1 || len(msgs) > 32 {
		return out, denied
	}
	for _, msg := range msgs {
		v := obj(msg)
		if len(v) != 2 || !slices.Contains([]string{"user", "system", "assistant"}, str(v["role"])) || str(v["content"]) == "" {
			return out, denied
		}
	}
	rules := []Rule{{Provider: Restrictions{Caps: c.caps()}, Spend: c.spend}}
	if lim, has := m["routing_limits"]; has {
		rule, err := narrower(lim)
		if err != nil {
			return out, denied
		}
		rules = append(rules, rule)
		delete(m, "routing_limits")
	}
	q := Chat{Model: c.model, Params: Params{Max: num(m["max_tokens"])}}
	if q.Max < 1 || q.Max > c.output {
		return out, denied
	}
	if t, ok := m["temperature"]; ok {
		n, ok := t.(json.Number)
		v, err := n.Float64()
		if !ok || err != nil || v < 0 || v > 2 {
			return out, denied
		}
	}
	counts := map[string]int{}
	for _, x := range s.Endpoints {
		counts[strings.ToLower(x.Name)]++
	}
	s.Endpoints = slices.Clone(s.Endpoints)
	for i, x := range s.Endpoints {
		if !slices.Contains(x.Parameters, "max_tokens") || m["temperature"] != nil && !slices.Contains(x.Parameters, "temperature") {
			s.Endpoints[i].Context = 0
		}
		if counts[strings.ToLower(x.Name)] != 1 { // Keep multiple variants of one provider, reject shared display names across providers.
			for _, y := range s.Endpoints {
				if strings.EqualFold(x.Name, y.Name) && y.Provider != x.Provider {
					s.Endpoints[i].Context = 0
				}
			}
		}
		s.Endpoints[i].Parameters = append(slices.Clone(x.Parameters), "max_completion_tokens")
	}
	w := Work{Input: len(body) + 64*len(msgs) + 256}
	d, e := pick(s, q, w, rules, 3)
	out.Audit = d.Decision
	out.Audit.ID = fmt.Sprintf("%x", randomID())
	out.Audit.AgeSeconds = time.Now().Unix() - s.AsOf
	if e != nil {
		out.Audit.Outcome = "denied"
		return out, denied
	}
	for _, a := range d.Selected {
		for _, x := range s.Endpoints {
			if a.Slug == x.Slug {
				out.Names = append(out.Names, x.Name)
			}
		}
	}
	m["provider"] = d.provider
	out.Wire, e = json.Marshal(m)
	return out, e
}
func randomID() []byte { var b [12]byte; rand.Read(b[:]); return b[:] }
func (r Result) Log(outcome string, attempts int, reported string) {
	a := r.Audit
	a.Outcome = outcome
	a.Attempts = attempts
	for _, n := range r.Names {
		if strings.EqualFold(reported, n) {
			a.ReportedProvider = n
		}
	}
	b, _ := json.Marshal(a)
	log.Print(string(b))
}

// SelectDedicatedModel runs in the isolated same-image helper with no key or transport.
func SelectDedicatedModel(b []byte) (Result, error) {
	m, e := document(b)
	if e != nil {
		return Result{}, denied
	}
	c, _ := config(DedicatedModel)
	ts, err := mTime(m["observed"])
	if err != nil {
		return Result{}, denied
	}
	snap, e := c.snapshot(obj(m["account"]), obj(m["catalog"]), obj(m["zdr"]), ts)
	if e != nil {
		return Result{}, denied
	}
	body, e := json.Marshal(m["payload"])
	if e != nil {
		return Result{}, denied
	}
	return c.build(body, snap)
}
func mTime(t any) (int64, error) {
	n, ok := t.(json.Number)
	if !ok {
		return 0, denied
	}
	return n.Int64()
}
func ValidObject(b []byte) bool { _, e := document(b); return e == nil }
func (r Result) Providers() []string {
	var tags []string
	for _, p := range r.Audit.Selected {
		tags = append(tags, p.Slug)
	}
	return tags
}
func (r Result) Accept(b []byte) (string, bool) {
	m, e := document(b)
	if e != nil || m["error"] != nil || r.expected.model == "" || m["model"] != r.expected.model && m["model"] != r.expected.canonical || len(rows(m["choices"])) != 1 {
		return "", false
	}
	reported := str(m["provider"])
	u := obj(m["usage"])
	amount, ok := u["cost"].(json.Number)
	if !ok || num(u["prompt_tokens"]) < 0 || num(u["completion_tokens"]) < 0 {
		return "", false
	}
	cost, err := amount.Float64()
	if err != nil || cost < 0 || cost >= 1 {
		return "", false
	}
	for _, n := range r.Names {
		if strings.EqualFold(reported, n) {
			return n, true
		}
	}
	return "", false
}
