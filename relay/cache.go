package cheapest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"
	"unicode/utf8"
)

var denied = errors.New("protected chat denied")

const limit = 2 << 20

// Scope is resolved from trusted configuration, never a request header.
type Scope struct{ Model, Account, Route, Caller, Revision string }
type Endpoint struct {
	Name                                               string
	PromptMax                                          *int
	Provider, ID, Slug, Tier, Quantization, Visibility string
	Status                                             *int
	Exact, ZDR, SafetyRetention, Collection, ExtraFees *bool
	Context, Output                                    int
	Parameters                                         []string
	Rates                                              map[string]string
}
type Snapshot struct {
	Scope     Scope
	AsOf      int64
	Complete  bool
	Endpoints []Endpoint
}
type Reader interface {
	Read(context.Context, Scope) (Snapshot, error)
}
type HTTPReader struct{ URL string }

// Only the normalized, policy-scoped catalog is supported.
func (r HTTPReader) Read(ctx context.Context, s Scope) (Snapshot, error) {
	var d Snapshot
	u, e := url.Parse(r.URL)
	if e != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && !(u.Scheme == "http" && u.Hostname() == "127.0.0.1")) {
		return d, denied
	}
	q := url.Values{"model": {s.Model}, "caller": {s.Caller}, "account": {s.Account}, "route": {s.Route}, "revision": {s.Revision}}
	u.RawQuery = q.Encode()
	req, e := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if e != nil {
		return d, denied
	}
	client := http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return denied }}
	resp, e := client.Do(req)
	if e != nil {
		return d, denied
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if resp.StatusCode != 200 || e != nil || decode(b, &d) != nil {
		return d, denied
	}
	return d, nil
}

// Reject duplicate/case-aliased keys, nulls and multiple documents before
// encoding/json can collapse them. Schema names are case-sensitive.
func unique(d *json.Decoder, depth int) error {
	return walk(d, depth, false)
}
func walk(d *json.Decoder, depth int, allowNull bool) error {
	if depth > 32 {
		return denied
	}
	v, e := d.Token()
	if e != nil || (v == nil && !allowNull) {
		return denied
	}
	t, ok := v.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if t == '{' {
			key, e := d.Token()
			k, ok := key.(string)
			if e != nil || !ok || seen[k] {
				return denied
			}
			seen[k] = true
		}
		if walk(d, depth+1, allowNull) != nil {
			return denied
		}
	}
	_, e = d.Token()
	return e
}
func parse(b []byte) (any, error) {
	if len(b) > limit || !utf8.Valid(b) || !json.Valid(b) {
		return nil, denied
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if unique(d, 0) != nil {
		return nil, denied
	}
	var x any
	d = json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	e := d.Decode(&x)
	return x, e
}
func shape(x, y any) bool {
	switch m := x.(type) {
	case map[string]any:
		n, ok := y.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range m {
			w, ok := n[k]
			if !ok || !shape(v, w) {
				return false
			}
		}
	case []any:
		n, ok := y.([]any)
		if !ok || len(m) != len(n) {
			return false
		}
		for i, v := range m {
			if !shape(v, n[i]) {
				return false
			}
		}
	}
	return true
}
func decode(b []byte, out any) error {
	x, e := parse(b)
	if e != nil {
		return denied
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(out) != nil {
		return denied
	}
	data, e := json.Marshal(out)
	var y any
	if e != nil || json.Unmarshal(data, &y) != nil || !shape(x, y) {
		return denied
	}
	return nil
}

var ident = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,80}$")

type entry struct {
	done  chan struct{}
	value Snapshot
	err   error
	start time.Time
}
type cache struct {
	sync.Mutex
	entries  map[Scope]*entry
	reader   Reader
	now      func() time.Time
	ttl      time.Duration
	capacity int
}

func (c *cache) fresh(s Snapshot) bool {
	now := c.now()
	then := time.Unix(s.AsOf, 0)
	return s.AsOf > 0 && !then.After(now) && now.Before(then.Add(c.ttl))
}
func (c *cache) get(ctx context.Context, k Scope) (Snapshot, error) {
	c.Lock()
	if a := c.entries[k]; a != nil {
		select {
		case <-a.done:
			if c.fresh(a.value) {
				c.Unlock()
				return a.value, nil
			}
			delete(c.entries, k)
		default:
			c.Unlock()
			select {
			case <-ctx.Done():
				return Snapshot{}, denied
			case <-a.done:
				if a.err != nil || !c.fresh(a.value) {
					return Snapshot{}, denied
				}
				return a.value, nil
			}
		}
	}
	if len(c.entries) >= c.capacity {
		var victim *entry
		var key Scope
		for key0, a := range c.entries {
			select {
			case <-a.done:
				if victim == nil || a.start.Before(victim.start) {
					victim = a
					key = key0
				}
			default:
			}
		}
		if victim == nil {
			c.Unlock()
			return Snapshot{}, denied
		}
		delete(c.entries, key)
	}
	a := &entry{done: make(chan struct{}), start: c.now()}
	c.entries[k] = a
	c.Unlock()
	v, e := c.reader.Read(ctx, k)
	if e != nil || v.Scope != k || !v.Complete || v.Endpoints == nil || len(v.Endpoints) > 4096 || !c.fresh(v) {
		e = denied
	}
	c.Lock()
	defer c.Unlock()
	if e != nil {
		delete(c.entries, k)
		v = Snapshot{}
	}
	a.value, a.err = v, e
	close(a.done)
	return v, e
}
