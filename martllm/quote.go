// Package martllm observes public marketplace prices. A Quote carries no
// seller identity and cannot be submitted as an OpenRouter endpoint.
package martllm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"time"
)

type Quote struct {
	Model        string    `json:"model"`
	Observed     time.Time `json:"observed_utc"`
	Basis        string    `json:"basis"`
	Input        string    `json:"input_usd_per_million"`
	Output       string    `json:"output_usd_per_million"`
	Read         string    `json:"read_usd_per_million"`
	Write        string    `json:"write_usd_per_million,omitempty"`
	WriteUnknown bool      `json:"write_unknown,omitempty"`
}

var unavailable = errors.New("no verifiable current marketplace quote")
var model = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*/[a-z0-9][a-z0-9_.-]*$`)
var decimal = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})(\.[0-9]{1,24})?$`)

// Current performs only a credential-free GET on a fixed origin.
func Current(ctx context.Context, id string) (Quote, error) {
	q, err := Observe(ctx, id)
	if q.WriteUnknown {
		return Quote{}, unavailable
	}
	return q, err
}

// Observe is for price history only. If both representations of the cache
// write price are absent, it records a partial quote. Current stays strict.
func Observe(ctx context.Context, id string) (Quote, error) {
	return current(ctx, id, nil)
}

func current(ctx context.Context, id string, rt http.RoundTripper) (Quote, error) {
	if len(id) > 192 || !model.MatchString(id) {
		return Quote{}, unavailable
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.martllm.com/v1/models/"+id, nil)
	if e != nil {
		return Quote{}, unavailable
	}
	client := http.Client{Timeout: 8 * time.Second, Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error { return unavailable }}
	r, e := client.Do(req)
	if e != nil {
		return Quote{}, unavailable
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return Quote{}, unavailable
	}
	b, e := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
	if e != nil || len(b) > 1<<20 {
		return Quote{}, unavailable
	}
	return parse(id, b)
}

func parse(id string, b []byte) (Quote, error) {
	var item struct {
		ID, Type  string
		Available bool
		Endpoints []string
		Pricing   map[string]json.RawMessage
	}
	if json.Unmarshal(b, &item) != nil || item.ID != id || item.Type != "chat" || !item.Available || !slices.Contains(item.Endpoints, "/v1/chat/completions") {
		return Quote{}, unavailable
	}
	p := item.Pricing
	if string(p["unit"]) != `"1M tokens"` || string(p["price_basis"]) != `"offers_now"` {
		return Quote{}, unavailable
	}
	var rates [4]string
	for i, pair := range [][2]string{{"input_usd", "prompt"}, {"output_usd", "completion"}, {"cache_read_usd", "input_cache_read"}, {"cache_write_usd", "input_cache_write"}} {
		if pair[0] == "cache_write_usd" && p[pair[0]] == nil && p[pair[1]] == nil {
			continue
		}
		million := string(p[pair[0]])
		var token string
		if !decimal.MatchString(million) || json.Unmarshal(p[pair[1]], &token) != nil || !decimal.MatchString(token) {
			return Quote{}, unavailable
		}
		a, _ := new(big.Rat).SetString(million)
		t, _ := new(big.Rat).SetString(token)
		if a.Cmp(t.Mul(t, big.NewRat(1000000, 1))) != 0 {
			return Quote{}, unavailable
		}
		rates[i] = million
	}
	return Quote{Model: id, Observed: time.Now().UTC(), Basis: "offers_now", Input: rates[0], Output: rates[1], Read: rates[2], Write: rates[3], WriteUnknown: rates[3] == ""}, nil
}
