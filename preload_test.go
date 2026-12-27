package cheapest

import (
	"context"
	"testing"
)

func TestPreloadedWire(t *testing.T) {
	f := setup(t, "preload")
	svc := &Service{plugin: f.p}
	ctx := context.Background()
	f.check(t, "", "")
	if svc.RefreshCatalog(ctx, "untrusted") == nil || f.reads != 0 {
		t.Fatal("untrusted lookup")
	}
	if err := svc.RefreshCatalog(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	f.check(t, "[a/std b/std c/std]", "")
	if _, e := f.call("two", ""); e == nil || f.reads != 1 {
		t.Fatal("scope crossed or request fetched data")
	}
	f.now.Add(1)
	f.endpoints = []Endpoint{ep("c", "0.1")}
	if err := svc.RefreshCatalog(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	f.check(t, "[c/std]", "")
	f.fail = true
	if svc.RefreshCatalog(ctx, "one") == nil {
		t.Fatal("failed refresh")
	}
	f.check(t, "", "")
	f.fail = false
	f.now.Add(-1)
	if svc.RefreshCatalog(ctx, "one") == nil {
		t.Fatal("older view restored")
	}
	f.check(t, "", "")
	f.now.Add(2)
	if err := svc.RefreshCatalog(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	f.now.Add(60)
	f.check(t, "", "")
	if f.reads != 5 || len(f.wire) != 2 {
		t.Fatal("unexpected request count", f.reads, len(f.wire))
	}
}
func TestPreloadedRevokedInFlight(t *testing.T) {
	f := setup(t, "preload-replace")
	svc := &Service{plugin: f.p}
	if err := svc.RefreshCatalog(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	f.check(t, "", "")
	f.check(t, "", "")
	if f.reads != 2 || f.guardHits != 1 {
		t.Fatal("withdrawal missed")
	}
}
func TestPreloadedNoBlocking(t *testing.T) {
	f := setup(t, "preload")
	svc := &Service{plugin: f.p}
	if err := svc.RefreshCatalog(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	slot := f.p.preloaded["one"]
	slot.writer.Lock()
	defer slot.writer.Unlock()
	if svc.RefreshCatalog(context.Background(), "one") == nil {
		t.Fatal("concurrent read")
	}
	f.check(t, "[a/std b/std c/std]", "")
	if f.reads != 1 {
		t.Fatal("extra lookup")
	}
}
