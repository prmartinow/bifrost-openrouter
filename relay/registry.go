package cheapest

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
)

//go:embed models.json
var registry []byte

type definition struct {
	Canonical    string   `json:"canonical"`
	Caps         []string `json:"caps"`
	Route        string   `json:"route"`
	Scope        string   `json:"scope"`
	Pin          string   `json:"pin"`          // external study reference, never a dispatch instruction
	RequestCost  bool     `json:"request_cost"` // Deprecated. All models use request cost regardless of this value.
	UnknownQuant []string `json:"unknown_quant"`
}

var exactModel = regexp.MustCompile("^[a-z0-9][a-z0-9.-]*/[a-z0-9][a-z0-9.-]*$")

func definitions(data []byte) (map[string]definition, error) {
	var all map[string]definition
	if decode(data, &all) != nil || len(all) == 0 {
		return nil, denied
	}
	seen := map[string]bool{}
	for name, m := range all {
		if !exactModel.MatchString(name) || !exactModel.MatchString(m.Canonical) || name == "openrouter/auto" || len(m.Caps) != 3 || seen[m.Route] || !ident.MatchString(m.Route) || !slices.Contains([]string{"operator", "operator+study", "operator+held-study"}, m.Scope) {
			return nil, denied
		}
		seen[m.Route] = true
		for _, v := range m.Caps {
			if money(v) == nil {
				return nil, denied
			}
		}
	}
	return all, nil
}

var registered, registryError = definitions(registry)

func config(id string) (Config, error) {
	v, ok := registered[id]
	if registryError != nil || !ok {
		return Config{}, denied
	}
	out := 1024
	if id == DedicatedModel {
		out = 2048
	}
	return Config{id, v.Canonical, v.Route, out, "0.10"}, nil
}
func (c Config) caps() map[string]json.Number {
	p := registered[c.model].Caps
	return map[string]json.Number{"prompt": json.Number(p[0]), "completion": json.Number(p[1]), "input_cache_read": json.Number(p[2]), "request": "0", "input_cache_write": "0"}
}

// Dedicated model stays exclusively on its original metered operator relay.
func Shared(id string) bool {
	_, ok := registered[id]
	return registryError == nil && ok && id != DedicatedModel
}
func SharedGates(client *http.Client, token string) (map[string]*Gate, error) {
	if registryError != nil || !Shared(DefaultModel) {
		return nil, denied
	}
	gates := make(map[string]*Gate)
	for id := range registered {
		if !Shared(id) {
			continue
		}
		g, e := NewGate(id, client, token)
		if e != nil {
			return nil, e
		}
		gates[id] = g
	}
	return gates, nil
}

type Limits struct {
	Only   []string          `json:"only"`
	Ignore []string          `json:"ignore"`
	Quant  []string          `json:"quantizations"`
	Caps   map[string]string `json:"max_price"`
	Single bool              `json:"single"`
	Spend  string            `json:"max_usd"`
}

func narrower(x any) (Rule, error) {
	var v Limits
	b, e := json.Marshal(x)
	if e != nil || decode(b, &v) != nil || len(obj(x)) == 0 {
		return Rule{}, denied
	}
	p := Restrictions{Only: v.Only, Ignore: v.Ignore, Quant: v.Quant, Caps: map[string]json.Number{}}
	for k, raw := range v.Caps {
		if money(raw) == nil {
			return Rule{}, denied
		}
		p.Caps[k] = json.Number(raw)
	}
	r := Rule{Provider: p, Single: v.Single, Spend: v.Spend}
	if _, present := obj(x)["max_usd"]; present && money(r.Spend) == nil {
		return Rule{}, denied
	}
	_, e = intersect([]Rule{r}, 3, 1, 1)
	return r, e
}
