package martllm

import (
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
