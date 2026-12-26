package cheapest

import (
	"context"
	"net"
	"net/http"
	"slices"
	"time"

	bf "github.com/maximhq/bifrost/core"
	s "github.com/maximhq/bifrost/core/schemas"
)

// Service owns a dedicated, immutable protected lane. Do not mount any
// generic Bifrost fallback handler for its route, even on startup failure.
type Service struct {
	plugin *Plugin
	core   *bf.Bifrost
	guard  *http.Server
}

// Preserve the real account's key selection and policy. There is only
// one outbound provider and no direct upstream in this core.
type protectedAccount struct {
	source s.Account
	config s.ProviderConfig
}

func (a protectedAccount) GetConfiguredProviders() ([]s.ModelProvider, error) {
	return []s.ModelProvider{s.OpenRouter}, nil
}
func (a protectedAccount) GetKeysForProvider(ctx context.Context, p s.ModelProvider) ([]s.Key, error) {
	if p != s.OpenRouter {
		return nil, denied
	}
	return a.source.GetKeysForProvider(ctx, p)
}
func (a protectedAccount) GetConfigForProvider(p s.ModelProvider) (*s.ProviderConfig, error) {
	if p != s.OpenRouter {
		return nil, denied
	}
	c := a.config
	return &c, nil
}

// Open wraps a dedicated native core config after authentication wiring.
// An explicit target is compulsory, even for the local fixture.
func Open(ctx context.Context, c s.BifrostConfig, config []byte, d Dependencies, target string) (*Service, error) {
	p, e := New(config, d)
	if e != nil || c.Account == nil || c.MCPConfig != nil {
		return nil, denied
	}
	for _, old := range c.LLMPlugins {
		if old.GetName() == p.GetName() {
			return nil, denied
		}
	}
	list, e := c.Account.GetConfiguredProviders()
	if e != nil || !slices.Contains(list, s.OpenRouter) {
		return nil, denied
	}
	original, e := c.Account.GetConfigForProvider(s.OpenRouter)
	if e != nil || original == nil {
		return nil, denied
	}
	pc := *original
	n := pc.NetworkConfig
	if n.MaxRetries != 0 || n.BaseURL != "" || n.InsecureSkipVerify || n.CACertPEM != nil || len(n.ExtraHeaders) != 0 || pc.ProxyConfig != nil || pc.CustomProviderConfig != nil || pc.PromptCache != nil || pc.SendBackRawRequest || pc.SendBackRawResponse || pc.StoreRawRequestResponse || len(pc.InjectedTools) > 0 {
		return nil, denied
	}
	h, e := p.Guard(target)
	if e != nil {
		return nil, denied
	}
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		return nil, denied
	}
	server := &http.Server{Handler: h, ReadTimeout: 10 * time.Second, WriteTimeout: 90 * time.Second, MaxHeaderBytes: 32768}
	pc.NetworkConfig.BaseURL = "http://" + l.Addr().String()
	c.Account = protectedAccount{c.Account, pc}
	c.LLMPlugins = append(slices.Clone(c.LLMPlugins), p)
	core, e := bf.Init(ctx, c)
	if e != nil {
		l.Close()
		return nil, denied
	}
	go server.Serve(l)
	return &Service{p, core, server}, nil
}

func (svc *Service) Chat(ctx *s.BifrostContext, route, caller string, b []byte) (*s.BifrostChatResponse, *s.BifrostError) {
	return svc.plugin.chat(ctx, svc.core, route, caller, b)
}
func (svc *Service) Close() error {
	svc.core.Shutdown()
	return svc.guard.Close()
}
