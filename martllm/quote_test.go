package martllm

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

const sample = `{"id":"sample/chat","type":"chat","available":true,"endpoints":["/v1/chat/completions"],"pricing":{"price_basis":"offers_now","unit":"1M tokens","input_usd":0.012345,"output_usd":2,"cache_read_usd":0.001,"cache_write_usd":0.3,"prompt":"0.000000012345","completion":"0.000002","input_cache_read":"0.000000001","input_cache_write":"0.0000003"}}`

func TestReject(t *testing.T) {
	for _, pair := range [][2]string{{"offers_now", "paid_7d"}, {"true", "false"}, {"1M tokens", "1K tokens"}, {"sample/chat", "other/chat"}, {"cache_read_usd", "missing"}, {"0.012345", "0.012346"}, {"0.000002", "-2"}, {"chat/completions", "responses"}} {
		if _, e := parse("sample/chat", []byte(strings.Replace(sample, pair[0], pair[1], 1))); e == nil {
			t.Errorf("accepted %v", pair)
		}
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestReadOnly(t *testing.T) {
	calls := 0
	rt := transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.URL.String() != "https://api.martllm.com/v1/models/sample/chat" || r.Header.Get("Authorization") != "" || r.Body != nil {
			t.Fatal("unexpected request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(sample))}, nil
	})
	if _, e := current(t.Context(), "sample/../chat", rt); e == nil {
		t.Fatal("path accepted")
	}
	q, e := current(t.Context(), "sample/chat", rt)
	if e != nil || calls != 1 || q.Input != "0.012345" || q.Write != "0.3" || q.Read != "0.001" || q.Output != "2" {
		t.Fatalf("quote %+v, calls %d, error %v", q, calls, e)
	}
}

func TestCacheWriteEvidence(t *testing.T) {
	const perMillion = `,"cache_write_usd":0.3`
	const perToken = `,"input_cache_write":"0.0000003"`
	without := strings.Replace(sample, perMillion, "", 1)
	partial := strings.Replace(without, perToken, "", 1)
	q, err := parse("sample/chat", []byte(partial))
	data, _ := json.Marshal(q)
	if err != nil || !q.WriteUnknown || q.Write != "" || q.Read != "0.001" || strings.Contains(string(data), "write_usd_per_million") || !strings.Contains(string(data), `"write_unknown":true`) {
		t.Fatalf("missing write treated as priced: %s", data)
	}
	for _, bad := range []string{without, strings.Replace(sample, perToken, "", 1), strings.Replace(sample, "0.0000003", "0.0000004", 1), strings.Replace(sample, "0.3,", "null,", 1)} {
		if _, e := parse("sample/chat", []byte(bad)); e == nil {
			t.Fatal("unverified write rate accepted")
		}
	}
	zero := strings.NewReplacer("0.3,", "0,", "0.0000003", "0").Replace(sample)
	q, err = parse("sample/chat", []byte(zero))
	if err != nil || q.WriteUnknown || q.Write != "0" {
		t.Fatal("explicit zero lost")
	}
}
