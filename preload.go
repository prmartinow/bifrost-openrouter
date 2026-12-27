package cheapest

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
)

// One immutable snapshot per trusted caller. Only refreshers take the lock.
type catalogSlot struct {
	writer sync.Mutex
	value  atomic.Pointer[Snapshot]
	newest int64
}

// RefreshCatalog is for the host's control plane. Never expose it to clients.
// A failed read withdraws that scope. No request can trigger a read or queue
// behind a refresh, and invalidating one caller never affects another.
func (svc *Service) RefreshCatalog(ctx context.Context, caller string) error {
	p := svc.plugin
	slot := p.preloaded[caller]
	if slot == nil || ctx == nil || ctx.Err() != nil || !slot.writer.TryLock() {
		return denied
	}
	defer slot.writer.Unlock()
	c := p.cfg
	k := Scope{c.Model, c.Account, c.Route, caller, c.Revision}
	v, err := p.cache.reader.Read(ctx, k)
	if err != nil || v.Scope != k || !v.Complete || v.Endpoints == nil || len(v.Endpoints) > 4096 || v.AsOf < slot.newest || !p.cache.fresh(v) {
		slot.value.Store(nil)
		return denied
	}
	// Detach maps, pointers and slices owned by the reader before publication.
	raw, err := json.Marshal(v)
	var snapshot Snapshot
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &snapshot) != nil || ctx.Err() != nil || !p.cache.fresh(snapshot) {
		slot.value.Store(nil)
		return denied
	}
	slot.newest = snapshot.AsOf
	slot.value.Store(&snapshot)
	return nil
}

func (p *Plugin) catalog(ctx context.Context, k Scope) (*Snapshot, error) {
	if !p.cfg.PreloadedOnly {
		v, err := p.cache.get(ctx, k)
		return &v, err
	}
	slot := p.preloaded[k.Caller]
	if slot == nil {
		return nil, denied
	}
	v := slot.value.Load()
	if v == nil || v.Scope != k || !p.cache.fresh(*v) {
		return nil, denied
	}
	return v, nil
}

func (p *Plugin) current(v *Snapshot) bool {
	if v == nil || !p.cache.fresh(*v) {
		return false
	}
	if !p.cfg.PreloadedOnly {
		return true
	}
	slot := p.preloaded[v.Scope.Caller]
	return slot != nil && slot.value.Load() == v
}
