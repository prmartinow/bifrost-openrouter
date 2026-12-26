// Command quotes prints one JSON record per model, including failures.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/prmartinow/bifrost-openrouter/martllm"
	"os"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: quotes publisher/model [...]")
		os.Exit(2)
	}
	out := json.NewEncoder(os.Stdout)
	code := 0
	for _, id := range os.Args[1:] {
		q, err := martllm.Current(context.Background(), id)
		var record any = q
		if err != nil {
			code = 1
			record = map[string]any{"model": id, "observed_utc": time.Now().UTC(), "unavailable": true}
		}
		if out.Encode(record) != nil {
			os.Exit(1)
		}
	}
	os.Exit(code)
}
