package cheapest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestWorkload(t *testing.T) {
	a, b, c := ep("a", "0.1"), ep("b", "0.9"), ep("c", "0.95")
	a.Rates["completion"] = "4"
	b.Rates["completion"] = "0.2"
	a.Rates["input_cache_read"] = "0.09"
	b.Rates["input_cache_read"] = "0.1"
	c.Rates["input_cache_read"] = "0.001"
	a.Rates["input_cache_write"] = "3"
	q := Chat{Params: Params{Max: 4096}}
	for _, tc := range []struct {
		name, want string
		w          Work
	}{
		{"fresh", "a/std", Work{Input: 10000, ExpectedOutput: 50}},
		{"output", "b/std", Work{Input: 10}},
		{"cache", "c/std", Work{Input: 10000, Read: 10000, ExpectedOutput: 50}},
		{"writes", "b/std", Work{Input: 10000, Write: 10000, ExpectedOutput: 50}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, e := pick(Snapshot{Endpoints: []Endpoint{c, a, b}}, q, tc.w, nil, 3)
			if e != nil || d.Selected[0].Slug != tc.want {
				t.Fatal(d, e)
			}
			t.Log(d.Selected)
		})
	}
}
func TestExact(t *testing.T) {
	a := ep("a", "0.1626")
	a.Rates["input_cache_read"] = "0.0054"
	a.Rates["completion"] = "0.70"
	a.Rates["input_cache_write"] = "0.02"
	a.Rates["request"] = "0.000002"
	q := Chat{Params: Params{Max: 100}}
	w := Work{Input: 1000, Read: 500, Write: 100, ExpectedOutput: 10}
	rules := []Rule{{Spend: "0.0002546", Provider: Restrictions{Caps: map[string]json.Number{"prompt": "0.1626", "completion": "0.70", "input_cache_read": "0.0054"}}}}
	d, e := pick(Snapshot{Endpoints: []Endpoint{a}}, q, w, rules, 1)
	if e != nil || d.Selected[0].ExpectedUSD != "0.000095000000000000" || d.Selected[0].BoundUSD != "0.000254600000000000" {
		t.Fatal(d, e)
	}
	for _, k := range []string{"prompt", "completion", "input_cache_read"} {
		old := a.Rates[k]
		a.Rates[k] = old + "000001"
		if _, e = pick(Snapshot{Endpoints: []Endpoint{a}}, q, w, rules, 1); e == nil {
			t.Fatal(k)
		}
		a.Rates[k] = old
	}
	rules[0].Spend = "0.000254599998"
	if _, e = pick(Snapshot{Endpoints: []Endpoint{a}}, q, w, rules, 1); e == nil {
		t.Fatal("estimated spend used for bound")
	}
}
func TestVariants(t *testing.T) {
	a, b, c := ep("a", "0.9"), ep("b", "0.1"), ep("c", "0.1")
	v := ep("a", "0.1")
	v.ID = "a-2"
	v.Slug = "a/cheap"
	z := ep("z", "0")
	z.Rates["request"] = "0.1"
	d, e := pick(Snapshot{Endpoints: []Endpoint{z, c, b, v, a}}, Chat{Params: Params{Max: 512}}, Work{Input: 100}, nil, 3)
	if e != nil || len(d.Selected) != 3 || d.Selected[0].Slug != "a/cheap" || d.Selected[1].Slug != "b/std" || d.Selected[2].Slug != "c/std" {
		t.Fatal(d)
	}
}
func TestRestrictionFailure(t *testing.T) {
	f := setup(t, "")
	for _, change := range []func(*Endpoint){
		func(x *Endpoint) { x.Exact = nil }, func(x *Endpoint) { x.Visibility = "private" }, func(x *Endpoint) { x.Visibility = "" }, func(x *Endpoint) { x.Status = nil }, func(x *Endpoint) { x.SafetyRetention = nil }, func(x *Endpoint) { *x.SafetyRetention = true }, func(x *Endpoint) { *x.Collection = true }, func(x *Endpoint) { x.ZDR = nil }, func(x *Endpoint) { *x.ZDR = false }, func(x *Endpoint) { x.ExtraFees = nil }, func(x *Endpoint) { x.Rates["request"] = "-1" }, func(x *Endpoint) { x.Slug = "a" }, func(x *Endpoint) { x.ID = "" }, func(x *Endpoint) { x.Slug = "b/std" }, func(x *Endpoint) { x.Tier = "" }, func(x *Endpoint) { x.Output = 255 }, func(x *Endpoint) { x.Context = 1255 }, func(x *Endpoint) { x.Rates["image"] = "0" }, func(x *Endpoint) { x.Quantization = "int8" }, func(x *Endpoint) { x.Rates["prompt"] = "NaN" },
	} {
		a := ep("a", "0.1")
		change(&a)
		f.endpoints = []Endpoint{a}
		f.now.Add(60)
		f.check(t, "", "")
	}
	for _, k := range categories {
		a := ep("a", "0.1")
		delete(a.Rates, k)
		f.endpoints = []Endpoint{a}
		f.now.Add(60)
		f.check(t, "", "")
	}
	a := ep("a", "0.1")
	b := ep("a", "0.1")
	b.ID = "a-2"
	b.Visibility = "private"
	f.endpoints = []Endpoint{a, b}
	f.now.Add(60)
	f.check(t, "", "")
	b.Slug = "a/second"
	b.ID = a.ID
	f.endpoints = []Endpoint{a, b}
	f.now.Add(60)
	f.check(t, "", "")
}
func TestRestrictions(t *testing.T) {
	for _, r := range [][]Rule{{{Tier: "priority"}, {Tier: "flex"}}, {{Context: 1099}}, {{Output: 99}}, {{Provider: Restrictions{Only: []string{"a"}}}, {Provider: Restrictions{Ignore: []string{"a/std"}}}}, {{Provider: Restrictions{Only: []string{"a"}}}, {Provider: Restrictions{Only: []string{"b"}}}}} {
		if _, e := pick(Snapshot{Endpoints: []Endpoint{ep("a", "0.1"), ep("b", "0.1")}}, Chat{Params: Params{Max: 100}}, Work{Input: 1000}, r, 2); e == nil {
			t.Fatal("widened")
		}
	}
}

type fakeReader func(context.Context, Scope) (Snapshot, error)

func (f fakeReader) Read(c context.Context, k Scope) (Snapshot, error) { return f(c, k) }
func TestBounded(t *testing.T) {
	n := 0
	c := cache{entries: map[Scope]*entry{}, capacity: 2, ttl: time.Minute, now: func() time.Time { return time.Unix(100, 0) }, reader: fakeReader(func(ctx context.Context, k Scope) (Snapshot, error) {
		n++
		return Snapshot{k, 100, true, []Endpoint{}}, nil
	})}
	for i := range 5 {
		if _, e := c.get(context.Background(), Scope{Revision: fmt.Sprint(i)}); e != nil || len(c.entries) > 2 {
			t.Fatal("capacity")
		}
	}
	if n != 5 {
		t.Fatal(n)
	}
}
func TestMalformed(t *testing.T) {
	for _, b := range []string{`{"x":true}`, `{"Complete":true,"complete":false}`, `{"Complete":true,"Complete":true}`, `{"AsOf":null}`, `{}{}`, strings.Repeat("[", 40) + strings.Repeat("]", 40)} {
		if decode([]byte(b), &Snapshot{}) == nil {
			t.Fatal(b)
		}
	}
}
