package cheapest

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRequestRanking(t *testing.T) {
	const id = "example/cost"
	const canonical = id + "-20250101"
	registered[id] = definition{Canonical: canonical, Route: "cost", Caps: []string{"1", "1", "1"}, Scope: "operator", RequestCost: true}
	defer delete(registered, id)
	c, err := config(id)
	if err != nil {
		t.Fatal(err)
	}
	doc := func(x any) meta {
		b, _ := json.Marshal(map[string]any{"data": x})
		m, e := document(b)
		if e != nil {
			t.Fatal(e)
		}
		return m
	}
	ep := func(tag, p, o, r string) any {
		v := endpoint(tag, p, o, r)
		v["model_id"] = id
		v["name"] = strings.Split(tag, "/")[0] + " | " + canonical
		return v
	}
	a := ep("a/fp4", "0.00000001", "0.0000007", "0.00000001")
	a2 := ep("a/fp8", "0.00000002", "0.0000008", "0.00000001")
	b := ep("b/fp4", "0.0000004", "0.0000001", "0")
	cheap := ep("b/fp4", "0.000000001", "0.0000001", "0")
	for _, test := range []struct {
		name string
		rows []any
		w    Work
		want string
	}{
		{"fresh", []any{a, a2, b}, Work{Input: 1000, ExpectedOutput: 10}, "a/fp4,b/fp4"},
		{"output", []any{a, b}, Work{Input: 20, ExpectedOutput: 900}, "b/fp4,a/fp4"},
		{"reads", []any{a, b}, Work{Input: 1000, Read: 1000, ExpectedOutput: 10}, "b/fp4,a/fp4"},
		{"repriced", []any{a, cheap}, Work{Input: 1000, ExpectedOutput: 10}, "b/fp4,a/fp4"},
		{"singleton", []any{b}, Work{Input: 1000}, "b/fp4"},
		{"empty", []any{}, Work{Input: 1000}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			snap, e := c.snapshot(doc([]any{map[string]any{"id": id, "canonical_slug": canonical}}), doc(map[string]any{"id": id, "endpoints": test.rows}), doc(test.rows), time.Now().Unix())
			if e != nil {
				t.Fatal(e)
			}
			for i := range snap.Endpoints {
				snap.Endpoints[i].Parameters = append(snap.Endpoints[i].Parameters, "max_completion_tokens")
			}
			s, e := pick(snap, Chat{Model: id, Params: Params{Max: 1000}}, test.w, []Rule{{Provider: Restrictions{Caps: c.caps()}}}, 3)
			if test.want == "" {
				if e == nil || s.provider != nil {
					t.Fatal("empty allowed")
				}
				return
			}
			if e != nil || !reflect.DeepEqual(s.provider["only"], strings.Split(test.want, ",")) || !reflect.DeepEqual(s.provider["only"], s.provider["order"]) || s.provider["allow_fallbacks"] != false {
				t.Fatalf("unexpected %v, %v", s.provider, e)
			}
		})
	}
}

// Exercise the final wire decision with and without the legacy registry flag.
// The same metadata must allow a different winning variant on the next request.
func TestRequestRankingOnWire(t *testing.T) {
	const fresh = "example/fresh"
	ids := []string{fresh}
	for id := range registered {
		ids = append(ids, id)
	}
	for _, id := range ids {
		t.Run(id, func(t *testing.T) {
			if id == fresh {
				registered[id] = definition{Canonical: id + "-20250101", Route: "test", Caps: []string{"1", "1", "1"}, Scope: "operator"}
				defer delete(registered, id)
			}
			c, err := config(id)
			if err != nil {
				t.Fatal(err)
			}
			doc := func(x any) meta {
				b, _ := json.Marshal(map[string]any{"data": x})
				m, err := document(b)
				if err != nil {
					t.Fatal(err)
				}
				return m
			}
			offer := func(tag, in, out string) any {
				v := endpoint(tag, in, out, "0.000000001")
				v["model_id"] = id
				v["name"] = strings.Split(tag, "/")[0] + " | " + c.canonical
				return v
			}
			rows := []any{
				offer("a/fp4", "0.000000001", "0.000000070"),
				offer("a/fp8", "0.000000018", "0.000000022"),
				offer("b/fp4", "0.000000040", "0.000000010"),
			}
			s, err := c.snapshot(doc([]any{map[string]any{"id": id, "canonical_slug": c.canonical}}), doc(map[string]any{"id": id, "endpoints": rows}), doc(rows), time.Now().Unix())
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				size, max int
				want      []string
			}{
				{1, 10, []string{"a/fp4", "b/fp4"}},
				{1, 1024, []string{"b/fp4", "a/fp8"}},
				{4096, 1024, []string{"a/fp4", "b/fp4"}},
			} {
				body, _ := json.Marshal(map[string]any{"model": id, "max_tokens": tc.max, "messages": []any{map[string]string{"role": "user", "content": strings.Repeat("x", tc.size)}}})
				result, err := c.build(body, s)
				if err != nil {
					t.Fatal(err)
				}
				wire, err := document(result.Wire)
				p := obj(wire["provider"])
				if err != nil || !reflect.DeepEqual(result.Providers(), tc.want) || !reflect.DeepEqual(p["only"], p["order"]) || p["allow_fallbacks"] != false {
					t.Fatalf("size=%d max=%d got %v, want %v", tc.size, tc.max, result.Providers(), tc.want)
				}
			}
		})
	}
}
