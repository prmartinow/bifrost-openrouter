package cheapest

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func endpoint(tag, p, c, cache string) map[string]any {
	name := strings.Split(tag, "/")[0]
	return map[string]any{"name": name + " | " + DefaultModel + "-20250101", "tag": tag, "provider_name": name, "model_id": DefaultModel,
		"status": 0, "max_completion_tokens": 1024, "max_prompt_tokens": nil, "context_length": 100000, "quantization": "fp4",
		"service_tier": nil, "supports_implicit_caching": true, "supported_parameters": []string{"max_tokens", "temperature"}, "pricing": map[string]string{"prompt": p, "completion": c, "input_cache_read": cache}, "safety_retention": false}
}
func TestNative(t *testing.T) {
	for _, test := range []string{"three", "too-expensive", "denied", "lost-privacy", "missing-cache", "missing-output", "write-surcharge", "stale", "offline", "wrong-account", "unknown-quant", "injected", "tier", "duplicate", "unseen-model", "max-prompt", "reprice", "independent"} {
		t.Run(test, func(t *testing.T) {
			cfg, _ := config(DefaultModel)
			a := endpoint("alpha/us", "0.000000084", "0.000000368", "0.000000082")
			all := []any{a}
			expect := []string(nil)
			ts := time.Now().Unix()
			user := map[string]any{"id": DefaultModel, "canonical_slug": cfg.canonical}
			m := map[string]any{"model": DefaultModel, "messages": []any{map[string]string{"role": "user", "content": "synthetic"}}, "max_tokens": 20}
			switch test {
			case "three", "reprice", "independent":
				all = append(all, endpoint("delta/fp4", "0.000000140", "0.000000480", "0.000000030"), endpoint("beta/fp4", "0.0000001170", "0.000000470", "0.0000000312"), endpoint("alpha/fp4", "0.000000130", "0.000000480", "0.000000030"), endpoint("zed/fp4", "0.00000014", "0.00000048", "0.000000030"))
				expect = []string{"alpha/us", "beta/fp4", "delta/fp4"}
				if test == "reprice" {
					a["pricing"].(map[string]string)["prompt"] = "0.000000142"
					expect = []string{"beta/fp4", "alpha/fp4", "delta/fp4"}
				}
				if test == "independent" {
					m["max_tokens"] = 1024
				}
			case "too-expensive":
				a["pricing"].(map[string]string)["input_cache_read"] = "0.0000000822"
			case "denied":
				all = []any{}
			case "lost-privacy":
				a["safety_retention"] = true
			case "missing-cache":
				delete(a["pricing"].(map[string]string), "input_cache_read")
			case "missing-output":
				delete(a["pricing"].(map[string]string), "completion")
			case "write-surcharge":
				a["pricing"].(map[string]string)["input_cache_write"] = "0.000000002"
			case "stale":
				ts -= 50
			case "offline":
				a["status"] = -5
			case "wrong-account":
				user["canonical_slug"] = "unrelated"
			case "unknown-quant":
				a["quantization"] = "unknown"
			case "injected":
				m["provider"] = map[string]bool{"allow_fallbacks": true}
			case "tier":
				a["service_tier"] = "flex"
			case "duplicate":
				all = append(all, a)
			case "unseen-model":
				m["model"] = DedicatedModel
			case "max-prompt":
				a["max_prompt_tokens"] = 4
			}
			encode := func(x any) []byte { b, _ := json.Marshal(x); return b }
			doc := func(x any) meta { a, _ := document(encode(map[string]any{"data": x})); return a }
			snap, e := cfg.snapshot(doc([]any{user}), doc(map[string]any{"id": DefaultModel, "endpoints": all}), doc(all), ts)
			var r Result
			if e == nil {
				r, e = cfg.build(encode(m), snap)
			}
			if (e == nil) != (expect != nil) || !reflect.DeepEqual(r.Providers(), expect) {
				t.Fatalf("expected %v got %+v err %v", expect, r, e)
			}
		})
	}
}

func TestMain(m *testing.M) {
	b, err := os.ReadFile("models.example.json")
	if err != nil {
		panic(err)
	}
	registered, registryError = definitions(b)
	if registryError != nil {
		panic(registryError)
	}
	os.Exit(m.Run())
}

func TestNoImplicitRoutes(t *testing.T) {
	if _, err := definitions([]byte("{}")); err == nil {
		t.Fatal("empty registry enabled")
	}
	if _, err := config("unknown/model"); err == nil {
		t.Fatal("unknown model accepted")
	}
}
