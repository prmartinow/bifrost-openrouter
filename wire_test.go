package cheapest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bf "github.com/maximhq/bifrost/core"
	s "github.com/maximhq/bifrost/core/schemas"
)

type account struct{ base string }

func (a account) GetConfiguredProviders() ([]s.ModelProvider, error) {
	return []s.ModelProvider{s.OpenRouter}, nil
}
func (a account) GetKeysForProvider(context.Context, s.ModelProvider) ([]s.Key, error) {
	return []s.Key{{ID: "fixture", Value: *s.NewSecretVar("synthetic"), Models: s.WhiteList{"*"}, Weight: 1}}, nil
}
func (a account) GetConfigForProvider(s.ModelProvider) (*s.ProviderConfig, error) {
	return &s.ProviderConfig{NetworkConfig: s.NetworkConfig{BaseURL: a.base, MaxRetries: 0}, ConcurrencyAndBufferSize: s.ConcurrencyAndBufferSize{Concurrency: 4, BufferSize: 32}}, nil
}

type fixture struct {
	sync.Mutex
	now              atomic.Int64
	endpoints        []Endpoint
	fail             bool
	reads, guardHits int
	wire             []map[string]any
	audit            []Decision
	mutate           string
	p                *Plugin
	core             *bf.Bifrost
}

func ep(name, price string) Endpoint {
	return Endpoint{Provider: name, ID: name + "-1", Slug: name + "/std", Tier: "default", Quantization: "fp16", Visibility: "public", Status: s.Ptr(0), Exact: s.Ptr(true), ZDR: s.Ptr(true), SafetyRetention: s.Ptr(false), Collection: s.Ptr(false), ExtraFees: s.Ptr(false), Context: 32000, Output: 4096, Parameters: []string{"max_completion_tokens", "tools", "service_tier"}, Rates: map[string]string{"prompt": price, "completion": "1", "input_cache_read": "0.01", "input_cache_write": "0", "request": "0"}}
}
func setup(t *testing.T, mode string) *fixture {
	t.Helper()
	f := &fixture{mutate: mode, endpoints: []Endpoint{ep("d", "0.4"), ep("b", "0.2"), ep("c", "0.3"), ep("a", "0.1")}}
	f.now.Store(1800000000)
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.Lock()
		defer f.Unlock()
		f.reads++
		if f.fail {
			w.WriteHeader(503)
			return
		}
		q := r.URL.Query()
		if r.Method != "GET" || r.Header.Get("Authorization") != "" || len(q) != 5 {
			t.Error("metadata leak")
		}
		snap := Snapshot{Scope{q.Get("model"), q.Get("account"), q.Get("route"), q.Get("caller"), q.Get("revision")}, f.now.Load(), true, f.endpoints}
		if mode == "foreign" {
			snap.Scope.Account = "foreign"
		}
		if mode == "stale" {
			snap.AsOf -= 60
		}
		json.NewEncoder(w).Encode(snap)
	}))
	t.Cleanup(meta.Close)
	out := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.Lock()
		defer f.Unlock()
		if r.Method != "POST" || r.URL.RequestURI() != "/v1/chat/completions" || r.Header.Get(header) != "" || r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("upstream envelope")
		}
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		recorded.Add(1)
		f.wire = append(f.wire, m)
		if mode == "outage" {
			f.endpoints[0].Rates["prompt"] = "0.001"
			w.WriteHeader(503)
			fmt.Fprint(w, `{"error":{"message":"outage"}}`)
			return
		}
		if mode == "redirect" {
			http.Redirect(w, r, "/other", 307)
			return
		}
		serving := ""
		if mode == "third" {
			serving = `"provider":"C",`
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{`+serving+`"id":"mock","model":"example/fixed","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	t.Cleanup(out.Close)
	cfg, _ := os.ReadFile("example.json")
	deps := Dependencies{Catalog: HTTPReader{meta.URL}, Now: func() time.Time { return time.Unix(f.now.Load(), 0) },
		Audit: func(a Decision) { f.Lock(); defer f.Unlock(); f.audit = append(f.audit, a) },
		Authorize: func(ctx context.Context, _ Scope, _ []byte) (Work, error) {
			if ctx.Value(s.BifrostContextKeyGovernanceVirtualKeyID) != "vk" || mode == "budget" {
				return Work{}, denied
			}
			return Work{Input: 1000, ExpectedOutput: 50}, nil
		},
		Bind: func(_ Scope, auth string) bool { return mode != "wrong-key" && auth == "Bearer synthetic" }}
	if _, err := New(cfg, deps); err == nil {
		t.Fatal("enabled by default")
	}
	if strings.HasPrefix(mode, "preload") {
		cfg = bytes.Replace(cfg, []byte(`"Enabled": false`), []byte(`"Enabled": false, "PreloadedOnly": true`), 1)
	}
	p, e := New(bytes.Replace(cfg, []byte("false"), []byte("true"), 1), deps)
	if e != nil {
		t.Fatal(e)
	}
	f.p = p
	guard, e := p.Guard(out.URL + "/v1/chat/completions")
	if e != nil {
		t.Fatal(e)
	}
	g := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.Lock()
		f.guardHits++
		f.Unlock()
		if mode == "drop" || mode == "rewrite" || mode == "swap" {
			var m map[string]any
			json.Unmarshal(b, &m)
			switch mode {
			case "drop":
				delete(m, "provider")
			case "rewrite":
				m["provider"] = map[string]any{"only": []string{"d/std"}}
			case "swap":
				m["model"] = "substitute"
			}
			b, _ = json.Marshal(m)
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		if mode == "expire" {
			f.now.Add(60)
		}
		if mode == "preload-replace" {
			f.Lock()
			f.endpoints = []Endpoint{}
			f.Unlock()
			if err := (&Service{plugin: p}).RefreshCatalog(context.Background(), "one"); err != nil {
				t.Error(err)
			}
		}
		guard.ServeHTTP(w, r)
		if mode == "repeat" {
			r.Body = io.NopCloser(bytes.NewReader(b))
			replay := httptest.NewRecorder()
			guard.ServeHTTP(replay, r)
			if replay.Code != 403 {
				t.Error("ticket reused")
			}
		}
	}))
	t.Cleanup(g.Close)
	plugins := []s.LLMPlugin{p}
	if mode == "missing" {
		plugins = nil
	}
	if mode == "pass-off" || mode == "fallback" || mode == "late" || mode == "plain" {
		plugins = append(plugins, inject{p, mode})
	}
	f.core, e = bf.Init(context.Background(), s.BifrostConfig{Account: account{g.URL}, LLMPlugins: plugins, InitialPoolSize: 4})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(f.core.Shutdown)
	return f
}

type inject struct {
	*Plugin
	mode string
}

func (i inject) GetName() string { return "fixture-mutation" }
func (i inject) PreRequestHook(ctx *s.BifrostContext, r *s.BifrostRequest) error {
	switch i.mode {
	case "pass-off":
		ctx.SetValue(s.BifrostContextKeyPassthroughExtraParams, false)
	case "fallback":
		r.ChatRequest.Fallbacks = []s.Fallback{{Provider: s.OpenRouter, Model: "bad"}}
	case "plain":
		return denied
	}
	return nil
}
func (i inject) PreLLMHook(ctx *s.BifrostContext, r *s.BifrostRequest) (*s.BifrostRequest, *s.LLMPluginShortCircuit, error) {
	if i.mode == "late" {
		ctx.SetValue(s.BifrostContextKeyPassthroughExtraParams, false)
	}
	return r, nil, nil
}
func (f *fixture) call(caller, extra string) (*s.BifrostChatResponse, *s.BifrostError) {
	ctx := s.NewBifrostContext(context.Background(), time.Time{})
	ctx.SetValue(s.BifrostContextKeyGovernanceVirtualKeyID, "vk")
	return f.p.chat(ctx, f.core, "internal-fixed-chat", caller, []byte(`{"model":"openrouter/example/fixed","messages":[{"role":"user","content":"DO-NOT-LOG"}],"max_completion_tokens":256`+extra+`}`))
}
func (f *fixture) check(t *testing.T, want string, extra string) {
	t.Helper()
	before := len(f.wire)
	r, e := f.call("one", extra)
	if want == "" {
		if e == nil || len(f.wire) != before {
			t.Fatal("denial failed")
		}
		t.Logf("rejected sends=0 guard=%d", f.guardHits)
		return
	}
	if e != nil || len(f.wire) != before+1 || r.Usage == nil || r.Usage.TotalTokens != 5 {
		t.Fatalf("expected 1 send, usage 5, got sends=%d guard=%d err=%v audit=%+v", len(f.wire)-before, f.guardHits, e, f.audit)
	}
	m := f.wire[before]
	p := m["provider"].(map[string]any)
	if m["model"] != "example/fixed" || p["allow_fallbacks"] != false || p["zdr"] != true || p["require_parameters"] != true || p["data_collection"] != "deny" || fmt.Sprint(p["only"]) != want || fmt.Sprint(p["order"]) != want {
		t.Fatal("wire mismatch", p)
	}
	log, _ := json.Marshal(f.audit)
	if strings.Contains(string(log), "DO-NOT-LOG") || strings.Contains(string(log), "synthetic") {
		t.Fatal("unsafe log")
	}
	t.Logf("sends=1 model=%s provider=%v usage=5", m["model"], p)
}

var recorded atomic.Int32

func TestMain(m *testing.M) {
	code := m.Run()
	fmt.Println("Total local recorder POSTs including unprotected control:", recorded.Load())
	os.Exit(code)
}
func TestNative(t *testing.T) { setup(t, "").check(t, "[a/std b/std c/std]", "") }

func TestGuards(t *testing.T) {
	for _, mode := range []string{"expire", "missing", "pass-off", "fallback", "late", "drop", "rewrite", "swap", "wrong-key", "budget", "foreign", "stale"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t, mode)
			f.check(t, "", "")
			if (mode == "drop" || mode == "late" || mode == "missing" || mode == "swap" || mode == "rewrite") && f.guardHits != 1 {
				t.Fatal("did not exercise final guard")
			}
			if mode == "pass-off" && f.guardHits != 0 {
				t.Fatal("short circuit failed")
			}
		})
	}
}
func TestPlainHookError(t *testing.T) { setup(t, "plain").check(t, "[a/std b/std c/std]", "") }
func TestIngress(t *testing.T) {
	f := setup(t, "")
	for _, extra := range []string{
		`"fallbacks":["openrouter/other"]`, `"models":[]`, `"model":"openrouter/auto"`, `"Model":"other"`, `"stream":true`, `"provider":{"order":["a"]}`, `"provider":{"only":["a"],"only":["b"]}`, `"provider":{"only":[]}`, `"provider":{"only":["d"],"ignore":["d/std"]}`, `"provider":{"max_price":{"prompt":0}}`, `"provider":{"quantizations":["int8"]}`, `"provider":{"unknown":true}`, `"provider":{"only":null}`, `"extra_params":{"provider":{"only":["d"]}}`, `"service_tier":"auto"`, `"raw_request_body":"body"`, `"provider":{"max_price":{"completion":-1}}`,
	} {
		f.check(t, "", ","+extra)
	}
	if _, e := f.call("untrusted", ""); e == nil {
		t.Fatal("caller")
	}
	if len(f.wire) > 0 {
		t.Fatal("escaped")
	}
}
func TestNarrow(t *testing.T) {
	f := setup(t, "")
	f.check(t, "[b/std c/std]", `,"provider":{"only":["a","b/std","c","blocked"],"ignore":["a/std"],"max_price":{"prompt":0.30,"completion":7},"data_collection":"allow","zdr":false}`)
	p := f.wire[0]["provider"].(map[string]any)["max_price"].(map[string]any)
	if p["prompt"] != 0.3 || p["completion"] != 5.0 {
		t.Fatal("price intersection")
	}
	f.check(t, "[a/std]", `,"provider":{"allow_fallbacks":false}`)
	f.check(t, "[d/std]", `,"provider":{"only":["d"]}`)
	if _, e := f.call("two", ""); e != nil || fmt.Sprint(f.wire[3]["provider"].(map[string]any)["only"]) != "[b/std c/std]" {
		t.Fatal("caller policy")
	}
	if f.reads != 2 {
		t.Fatal("scope cache")
	}
}
func TestToolTier(t *testing.T) {
	f := setup(t, "")
	for i := range f.endpoints {
		f.endpoints[i].Tier = "priority"
	}
	f.endpoints[0].Parameters = []string{"tools"}
	f.endpoints[1].Context = 1255
	f.endpoints[3].Parameters = []string{"max_completion_tokens", "service_tier"}
	f.check(t, "[c/std]", `,"service_tier":"priority","tools":[{"type":"function","function":{"name":"check","description":"test"}}]`)
	if f.wire[0]["service_tier"] != "priority" || f.wire[0]["tools"] == nil {
		t.Fatal("lost capability")
	}
}
func TestAvailability(t *testing.T) {
	f := setup(t, "")
	f.endpoints[1].Status = s.Ptr(-1)
	f.endpoints[3].Status = s.Ptr(-1)
	f.check(t, "[c/std d/std]", "")
	f.endpoints[0].Status = s.Ptr(-1)
	f.now.Add(60)
	f.check(t, "[c/std]", "")
	f.endpoints[2].Status = s.Ptr(-1)
	f.now.Add(60)
	f.check(t, "", "")
}
func TestRefresh(t *testing.T) {
	f := setup(t, "")
	f.fail = true
	f.check(t, "", "")
	f.fail = false
	f.check(t, "[a/std b/std c/std]", "")
	f.endpoints[0].Rates["prompt"] = "0.01"
	f.now.Add(59)
	f.check(t, "[a/std b/std c/std]", "")
	f.now.Add(1)
	f.check(t, "[d/std a/std b/std]", "")
	f.now.Add(60)
	f.fail = true
	f.check(t, "", "")
	f.fail = false
	f.endpoints = []Endpoint{}
	f.check(t, "", "")
	f.endpoints = []Endpoint{ep("b", "0.1")}
	f.check(t, "", "")
	f.now.Add(60)
	f.check(t, "[b/std]", "")
	if f.reads != 6 {
		t.Fatalf("reads %d", f.reads)
	}
}
func TestOutage(t *testing.T) {
	for _, mode := range []string{"outage", "redirect"} {
		f := setup(t, mode)
		f.call("one", "")
		if len(f.wire) != 1 || f.guardHits != 1 || fmt.Sprint(f.wire[0]["provider"].(map[string]any)["only"]) != "[a/std b/std c/std]" || f.audit[0].Attempts != 1 {
			t.Fatal("retry or widening")
		}
		t.Log(mode, "1 upstream, no retry", f.wire[0]["provider"])
		if mode == "outage" {
			f.now.Add(60)
			f.call("one", "")
			if len(f.wire) != 2 || fmt.Sprint(f.wire[1]["provider"].(map[string]any)["only"]) != "[d/std a/std b/std]" {
				t.Fatal("subsequent repricing")
			}
		}
	}
}
func TestReported(t *testing.T) {
	for _, mode := range []string{"", "third"} {
		f := setup(t, mode)
		f.check(t, "[a/std b/std c/std]", "")
		if mode == "" && f.audit[0].ReportedProvider != "" || mode == "third" && f.audit[0].ReportedProvider != "C" {
			t.Fatal("winner")
		}
	}
}
func TestConcurrent(t *testing.T) {
	f := setup(t, "")
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, e := f.call("one", "")
			if e != nil {
				t.Error("concurrent denial")
			}
		}()
	}
	wg.Wait()
	if f.reads != 1 || len(f.wire) != 20 || len(f.audit) != 20 {
		t.Fatal("counts", f.reads, len(f.wire), len(f.audit))
	}
	t.Log("20 sends, 1 refresh")
}

// Real adapter baseline outside protected route. Without server passthrough
// the recorder accepts the stripped request. Protected TestGuards/late refuses it.
func TestLostProvider200(t *testing.T) {
	f := setup(t, "")
	var sends atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["provider"] != nil || body["model"] != "legacy" {
			t.Error("unexpected baseline")
		}
		recorded.Add(1)
		sends.Add(1)
		fmt.Fprint(w, `{"id":"ok","model":"legacy","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"total_tokens":5}}`)
	}))
	defer server.Close()
	legacy, e := bf.Init(context.Background(), s.BifrostConfig{Account: account{server.URL}, LLMPlugins: []s.LLMPlugin{f.p}, InitialPoolSize: 4})
	if e != nil {
		t.Fatal(e)
	}
	defer legacy.Shutdown()
	r, err := legacy.ChatCompletionRequest(nil, &s.BifrostChatRequest{Provider: s.OpenRouter, Model: "legacy", Input: []s.ChatMessage{{Role: "user", Content: &s.ChatMessageContent{ContentStr: s.Ptr("fixture")}}}, Params: &s.ChatParameters{ExtraParams: map[string]any{"provider": map[string]any{"only": []string{"a/std"}}}}})
	if err != nil || sends.Load() != 1 || r.Usage.TotalTokens != 5 || len(f.audit) != 0 || f.reads != 0 {
		t.Fatal("unrelated regression")
	}
	t.Log("unprotected control only: one 200 with provider absent; usage unchanged")
}

type retrying struct{ account }

func (a retrying) GetConfigForProvider(p s.ModelProvider) (*s.ProviderConfig, error) {
	c, e := a.account.GetConfigForProvider(p)
	c.NetworkConfig.MaxRetries = 1
	return c, e
}
func TestService(t *testing.T) {
	f := setup(t, "")
	cfg, _ := os.ReadFile("example.json")
	cfg = bytes.Replace(cfg, []byte("false"), []byte("true"), 1)
	var sent atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorded.Add(1)
		sent.Add(1)
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		if fmt.Sprint(m["provider"].(map[string]any)["only"]) != "[b/std c/std]" {
			t.Error("wrong caller scope")
		}
		fmt.Fprint(w, `{"id":"ok","model":"example/fixed","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"total_tokens":8}}`)
	}))
	defer upstream.Close()
	endpoint := upstream.URL + "/v1/chat/completions"
	for _, source := range []s.Account{account{upstream.URL}, retrying{account{}}, nil} {
		if _, e := Open(context.Background(), s.BifrostConfig{Account: source}, cfg, f.p.deps, endpoint); e == nil {
			t.Fatal("unsafe config")
		}
	}
	core := s.BifrostConfig{Account: account{}, InitialPoolSize: 4}
	if _, e := Open(context.Background(), core, cfg, f.p.deps, ""); e == nil {
		t.Fatal("unguarded")
	}
	svc, e := Open(context.Background(), core, cfg, f.p.deps, endpoint)
	if e != nil {
		t.Fatal(e)
	}
	defer svc.Close()
	body := []byte(`{"model":"openrouter/example/fixed","messages":[{"role":"user","content":"test"}],"max_completion_tokens":256}`)
	for _, mode := range []string{"wrong-route", "override", "key", "raw", "passthrough", "no-vk", "spoof", "alternate-model", "unbounded", "ok"} {
		ctx := s.NewBifrostContext(context.Background(), time.Time{})
		route := "internal-fixed-chat"
		if mode != "no-vk" {
			ctx.SetValue(s.BifrostContextKeyGovernanceVirtualKeyID, "vk")
		}
		b := body
		switch mode {
		case "wrong-route":
			route = "other"
		case "override":
			ctx.SetValue(s.BifrostContextKeyURLPath, "/elsewhere")
		case "key":
			ctx.SetValue(s.BifrostContextKeyDirectKey, s.Key{ID: "untrusted"})
		case "raw":
			ctx.SetValue(s.BifrostContextKeyUseRawRequestBody, true)
		case "passthrough":
			ctx.SetValue(s.BifrostContextKeyPassthroughExtraParams, true)
		case "spoof":
			ctx.SetValue(s.BifrostContextKeyExtraHeaders, map[string][]string{header: {"fake"}})
		case "alternate-model":
			b = bytes.Replace(b, []byte("example/fixed"), []byte("openrouter/auto"), 1)
		case "unbounded":
			b = bytes.Replace(b, []byte("256"), []byte("0"), 1)
		}
		res, err := svc.Chat(ctx, route, "two", b)
		if mode == "ok" {
			if err != nil || res.Usage.TotalTokens != 8 || sent.Load() != 1 {
				t.Fatal("service", err)
			}
			t.Log("guarded service sends=1 usage=8")
		} else if err == nil || sent.Load() != 0 {
			t.Fatal("escape", mode)
		}
	}
}
func TestReuse(t *testing.T) { setup(t, "repeat").check(t, "[a/std b/std c/std]", "") }
func TestUnknownMetadata(t *testing.T) {
	f := setup(t, "")
	f.check(t, "[a/std b/std c/std]", "")
	f.now.Add(60)
	f.endpoints = nil
	f.check(t, "", "")
	f.endpoints = []Endpoint{ep("a", "0.1"), ep("a", "0.2")}
	f.endpoints[1].ID = "alias"
	f.endpoints[1].Slug = "a/std:private"
	f.check(t, "", "")
}
