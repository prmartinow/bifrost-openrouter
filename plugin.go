// Package cheapest implements a statically registered Bifrost LLM plugin,
// its protected native chat entry point and the mandatory final wire guard.
package cheapest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bf "github.com/maximhq/bifrost/core"
	s "github.com/maximhq/bifrost/core/schemas"
)

type Config struct {
	Enabled, PreloadedOnly          bool
	Route, Model, Account, Revision string
	Count, Capacity, TTLSeconds     int
	Operator, AccountRule           Rule
	Callers                         map[string]Rule
}
type Dependencies struct {
	Catalog Reader
	Now     func() time.Time
	Audit   func(Decision)
	// Authorize runs on already authenticated requests. Return a trusted
	// input bound and forecast for these exact bytes or deny.
	Authorize func(context.Context, Scope, []byte) (Work, error)
	// Bind verifies the final bearer belongs to this access scope.
	Bind func(Scope, string) bool
}
type Plugin struct {
	cfg       Config
	deps      Dependencies
	cache     cache
	tickets   sync.Map
	preloaded map[string]*catalogSlot
}

var _ s.LLMPlugin = (*Plugin)(nil)

func New(config []byte, d Dependencies) (*Plugin, error) {
	var c Config
	if decode(config, &c) != nil || !c.Enabled || c.Route == "" || !qualified.MatchString(c.Model) || strings.HasSuffix(c.Model, "/auto") || strings.HasPrefix(c.Model, "openrouter/") || c.Account == "" || c.Revision == "" || c.Count < 1 || c.Count > 3 || c.Capacity < 1 || c.Capacity > 4096 || c.TTLSeconds < 1 || c.TTLSeconds > 3600 || len(c.Callers) == 0 || d.Authorize == nil || d.Bind == nil || d.Audit == nil || d.Catalog == nil {
		return nil, denied
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	p := &Plugin{cfg: c, deps: d, cache: cache{entries: map[Scope]*entry{}, reader: d.Catalog, now: d.Now, ttl: time.Duration(c.TTLSeconds) * time.Second, capacity: c.Capacity}}
	if c.PreloadedOnly {
		if len(c.Callers) > c.Capacity {
			return nil, denied
		}
		p.preloaded = make(map[string]*catalogSlot, len(c.Callers))
		for caller := range c.Callers {
			if caller == "" {
				return nil, denied
			}
			p.preloaded[caller] = new(catalogSlot)
		}
	}
	return p, nil
}

type privateKey struct{}
type ticket struct {
	p            *Plugin
	scope        Scope
	chat         Chat
	work         Work
	input, ready [32]byte
	once, armed  atomic.Bool
	expected     any
	nonce        string
	snap         *Snapshot
	plan         selection
	mu           sync.Mutex
}

func nonce() string { var b [16]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func digest(r *s.BifrostChatRequest) [32]byte {
	b, _ := json.Marshal([]any{r.Provider, r.Model, r.Input, r.Params, r.GetExtraParams(), r.Fallbacks, r.SafeguardStage, r.CustomToolNames, r.RawRequestBody})
	return sha256.Sum256(b)
}
func bad() *s.BifrostError {
	return &s.BifrostError{StatusCode: s.Ptr(403), IsBifrostError: true, AllowFallbacks: s.Ptr(false), Error: &s.ErrorField{Message: denied.Error()}}
}
func (p *Plugin) GetName() string { return "fixed-openrouter" }
func (p *Plugin) Cleanup() error  { return nil }
func (p *Plugin) PostLLMHook(_ *s.BifrostContext, r *s.BifrostResponse, e *s.BifrostError) (*s.BifrostResponse, *s.BifrostError, error) {
	return r, e, nil
}

// A protected call cannot inherit a caller-supplied path, key, header,
// transport body, raw-capture request or parameter passthrough switch.
func unsafeOverrides(ctx *s.BifrostContext) bool {
	for _, key := range []s.BifrostContextKey{
		s.BifrostContextKeyDirectKey, s.BifrostContextKeyAPIKeyID, s.BifrostContextKeyAPIKeyName,
		s.BifrostContextKeyURLPath, s.BifrostContextKeyExtraHeaders, s.BifrostContextKeyLargePayloadReader,
	} {
		if ctx.Value(key) != nil {
			return true
		}
	}
	for _, key := range []s.BifrostContextKey{
		s.BifrostContextKeyUseRawRequestBody, s.BifrostContextKeyLargePayloadMode,
		s.BifrostContextKeySendBackRawRequest, s.BifrostContextKeySendBackRawResponse,
		s.BifrostContextKeyStoreRawRequestResponse, s.BifrostContextKeyCaptureRawRequest, s.BifrostContextKeyCaptureRawResponse,
	} {
		if ctx.Value(key) == true {
			return true
		}
	}
	return false
}

// chat is the only supported entry for the opt-in route. The host resolves
// route and caller before calling this method. Never derive them from body.
func (p *Plugin) chat(ctx *s.BifrostContext, client *bf.Bifrost, route, caller string, b []byte) (*s.BifrostChatResponse, *s.BifrostError) {
	t := &ticket{p: p, nonce: nonce()}
	id := nonce()
	defer func() {
		p.tickets.Delete(t.nonce)
		t.mu.Lock()
		a := t.plan.Decision
		t.mu.Unlock()
		a.ID = id
		if a.Outcome == "" {
			a.Outcome = "denied"
		}
		p.deps.Audit(a)
	}()
	c := p.cfg
	if ctx == nil || client == nil || ctx.Value(privateKey{}) != nil || route != c.Route || caller == "" || unsafeOverrides(ctx) || ctx.Value(s.BifrostContextKeyPassthroughExtraParams) != nil {
		return nil, bad()
	}
	if _, ok := c.Callers[caller]; !ok {
		return nil, bad()
	}
	q := &t.chat
	if decode(b, q) != nil || q.Model != "openrouter/"+c.Model || len(q.Messages) == 0 || q.Max < 16 || q.Stream {
		return nil, bad()
	}
	for _, m := range q.Messages {
		if !slices.Contains([]string{"system", "user", "assistant"}, m.Role) || m.Content == "" {
			return nil, bad()
		}
	}
	for _, v := range q.Tools {
		if v.Type != "function" || !ident.MatchString(v.Function.Name) || v.Function.Description == "" {
			return nil, bad()
		}
	}
	t.scope = Scope{c.Model, c.Account, route, caller, c.Revision}
	w, err := p.deps.Authorize(ctx, t.scope, bytes.Clone(b))
	if err != nil {
		return nil, bad()
	}
	t.work = w
	req := &s.BifrostChatRequest{Provider: s.OpenRouter, Model: c.Model, Params: &s.ChatParameters{}}
	if json.Unmarshal(b, req.Params) != nil {
		return nil, bad()
	}
	for _, m := range q.Messages {
		req.Input = append(req.Input, s.ChatMessage{Role: s.ChatMessageRole(m.Role), Content: &s.ChatMessageContent{ContentStr: s.Ptr(m.Content)}})
	}
	t.input = digest(req)
	ctx.SetValue(privateKey{}, t)
	res, e := client.ChatCompletionRequest(ctx, req)
	t.mu.Lock()
	sent := t.plan.Attempts == 1
	t.mu.Unlock()
	if !sent {
		return nil, bad()
	}
	return res, e
}

func (p *Plugin) PreRequestHook(ctx *s.BifrostContext, r *s.BifrostRequest) error {
	t, _ := ctx.Value(privateKey{}).(*ticket)
	if t == nil || t.p != p || !t.once.CompareAndSwap(false, true) {
		return nil
	}
	if r.RequestType != s.ChatCompletionRequest || r.ChatRequest == nil || digest(r.ChatRequest) != t.input {
		return nil
	}
	snap, e := p.catalog(ctx, t.scope)
	if e != nil {
		return nil
	}
	c := p.cfg
	sel, e := pick(*snap, t.chat, t.work, []Rule{c.Operator, c.AccountRule, c.Callers[t.scope.Caller]}, c.Count)
	sel.AgeSeconds = p.deps.Now().Unix() - snap.AsOf
	t.mu.Lock()
	t.plan = sel
	t.mu.Unlock()
	if e != nil {
		return nil
	}
	q := t.chat
	params := r.ChatRequest.Params
	params.ExtraParams = map[string]any{"provider": sel.provider}
	body := map[string]any{"model": c.Model, "messages": q.Messages, "max_completion_tokens": q.Max, "provider": sel.provider}
	if q.Tools != nil && len(q.Tools) > 0 {
		body["tools"] = q.Tools
	}
	if sel.tier != "default" || q.Tier != "" {
		params.ServiceTier = s.Ptr(s.BifrostServiceTier(sel.tier))
		body["service_tier"] = sel.tier
	}
	raw, e := json.Marshal(body)
	if e != nil {
		return nil
	}
	t.expected, e = parse(raw)
	if e != nil {
		return nil
	}
	ctx.SetValue(s.BifrostContextKeyPassthroughExtraParams, true)
	t.snap = snap
	t.ready = digest(r.ChatRequest)
	return nil
}

const header = "X-Decision-Ticket"

func (p *Plugin) PreLLMHook(ctx *s.BifrostContext, r *s.BifrostRequest) (*s.BifrostRequest, *s.LLMPluginShortCircuit, error) {
	t, _ := ctx.Value(privateKey{}).(*ticket)
	if t == nil {
		return r, nil, nil
	}
	if t.p != p || t.expected == nil || r.RequestType != s.ChatCompletionRequest || r.ChatRequest == nil || digest(r.ChatRequest) != t.ready || ctx.Value(s.BifrostContextKeyPassthroughExtraParams) != true || unsafeOverrides(ctx) || !p.current(t.snap) || !t.armed.CompareAndSwap(false, true) {
		return r, &s.LLMPluginShortCircuit{Error: bad()}, nil
	}
	p.tickets.Store(t.nonce, t)
	ctx.SetValue(s.BifrostContextKeyExtraHeaders, map[string][]string{header: {t.nonce}})
	return r, nil, nil
}

// Guard is a compulsory last-hop handler in the same process, reachable
// only by the protected core. No caller-supplied upstream or redirect.
func (p *Plugin) Guard(target string) (http.Handler, error) {
	u, e := url.Parse(target)
	if e != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/v1/chat/completions" && u.Path != "/api/v1/chat/completions" || !(u.Scheme == "http" && u.Hostname() == "127.0.0.1" || target == "https://openrouter.ai/api/v1/chat/completions") {
		return nil, denied
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport := &http.Transport{Protocols: protocols, DisableKeepAlives: true, ResponseHeaderTimeout: 60 * time.Second}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reject := func() { http.Error(w, "protected chat denied", 403) }
		v, ok := p.tickets.LoadAndDelete(r.Header.Get(header))
		if !ok || len(r.Header.Values(header)) != 1 || r.Method != "POST" || r.URL.RequestURI() != "/v1/chat/completions" || len(r.Header.Values("Authorization")) != 1 {
			reject()
			return
		}
		t := v.(*ticket)
		b, e := io.ReadAll(io.LimitReader(r.Body, limit+1))
		x, err := parse(b)
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") || len(auth) <= 7 || e != nil || err != nil || !reflect.DeepEqual(x, t.expected) || !p.current(t.snap) || !p.deps.Bind(t.scope, auth) {
			reject()
			return
		}
		req, e := http.NewRequestWithContext(r.Context(), "POST", target, bytes.NewReader(b))
		if e != nil {
			reject()
			return
		}
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		t.mu.Lock()
		t.plan.Attempts++
		t.plan.Outcome = "dispatched"
		t.mu.Unlock()
		resp, e := transport.RoundTrip(req)
		if e != nil {
			http.Error(w, "upstream unavailable", 502)
			return
		}
		defer resp.Body.Close()
		data, e := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if e != nil || len(data) > limit {
			http.Error(w, "unsupported response", 502)
			return
		}
		var reported struct {
			Provider string `json:"provider"`
		}
		if json.Unmarshal(data, &reported) == nil && ident.MatchString(strings.ToLower(reported.Provider)) {
			for _, a := range t.plan.Selected {
				if strings.HasPrefix(a.Slug, strings.ToLower(reported.Provider)+"/") {
					t.mu.Lock()
					t.plan.ReportedProvider = reported.Provider
					t.mu.Unlock()
					break
				}
			}
		}
		for k, values := range resp.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-ratelimit-") || strings.EqualFold(k, "Retry-After") || strings.EqualFold(k, "X-Request-Id") {
				w.Header()[k] = values
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		w.Write(data)
	}), nil
}
