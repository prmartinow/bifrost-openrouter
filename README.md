# Bifrost OpenRouter provider selection

Choose up to three distinct serving providers for **one fixed model**. This Go
module includes a static Bifrost plugin with a final request guard, a selector
for applications that already own the final relay, and a separate read-only
MartLLM price observer. Examples are synthetic. All routes start disabled.

## Build and test

Use Git and Go 1.27.4. The plugin targets
[Bifrost core at 8dd4e5c](https://github.com/maximhq/bifrost/tree/8dd4e5ce78e8571546a0020561ae66b141cc4ceb/core).
From a clean checkout run

```sh
./scripts/prepare.sh
go mod download
go vet -mod=readonly ./...
go test -mod=readonly -count=1 -cover ./...
go build -mod=readonly ./...
```

Preparation fetches the pinned upstream tree. Tests run against local HTTP
fixtures with synthetic credentials. They exercise the real Bifrost adapter
and inspect outbound JSON, request counts and response accounting. See
[wire_test.go](wire_test.go) for a runnable integration example, including a
control where an unguarded adapter returns 200 after losing the provider object.
The fixtures simulate seller availability. They cannot certify remote routing.

## Embed the plugin

1. Use the same core revision and module replacements in your host Go module.
   Go only honors replace directives from the main module or workspace.
2. Start from [example.json](example.json). Configure the approved model,
   route, account, revision and individual callers. Enable only after the
   protected path is installed. Disabled or invalid configuration rejects
   initialization. Never fall through to an unprotected handler.
3. Call `cheapest.Open(ctx, bifrostConfig, configBytes, deps, target)` with
   target `https://openrouter.ai/api/v1/chat/completions`. The process needs
   private loopback. Reserve the route for `Service.Chat` and call
   `Service.Close` on shutdown. Keep retries at zero. Use a fresh Bifrost
   context and pass authenticated route and caller values from server state.
4. Keep key selection, virtual-key checks, rate limits, budget reservations,
   usage accounting, and any reconciliation in the host. Supply
   `Dependencies.Authorize` to validate the request and bound the workload,
   `Bind` to validate the final bearer against the same scope, and `Audit`
   for redacted decisions. Never log the body or bearer.
5. Supply a trusted `Reader` for complete, scoped [snapshots](cache.go).
   HTTPReader expects normalized metadata. Use the exact scope fields and UTC
   Unix seconds for AsOf. Unknown prices, ambiguous endpoints, expired data
   and empty eligibility fail closed. Keep policy revisions distinct.

For a shared service, set `PreloadedOnly` to true and allocate at least one
cache slot per configured caller. Have the trusted host call
`svc.RefreshCatalog(ctx, caller)` at startup and on its refresh schedule
before expiry, outside the inference handler. Give each read a bounded
context. A chat never starts or waits for a refresh in this mode. Its
authorization and bearer checks must also use local state. A cold, expired,
failed or empty scope denies dispatch. A replacement invalidates outstanding
tickets for the previous snapshot. Continue to enforce account withdrawal
and atomic reservations independently of catalog freshness. Existing
configurations without this option retain on-demand lookup.

Example body for the enabled synthetic route

```json
{"model":"openrouter/example/fixed","messages":[{"role":"user","content":"Hello"}],"max_completion_tokens":128}
```

The native entry point accepts non-streaming text chat, limited function
descriptions, service tier and narrowing provider constraints. A plain
PreRequestHook error does not reliably block dispatch on this pin. PreLLMHook
short-circuits failures and a single-use ticket binds the final serialized
request. The guard checks the complete body and scope before dispatch.
Use the protected entry point, short circuit and final guard together.

## Pricing

Token rates use decimal USD per million tokens. Request fees use USD per call.
Expected cost adds fresh input, cache reads, incremental writes, forecast
output and the request fee. Default forecasts assume no hits and the full
output allowance. Admission bounds every input token at the higher of a read
or fresh input plus a write, and reserves for maximum output. Use a conservative
input bound from your host. Account, operator and caller limits intersect.

Keep the cheapest eligible variant per provider and sort by cost, then slug.
Freeze one to three for the request, emit identical provider.only and
provider.order, require parameters and disable fallbacks. Record a reported
identity only when known. Order alone cannot establish the serving provider.

## Existing relay integration

[relay](relay) is a separate final-hop implementation. Its embedded
`models.json` is empty. Prepare a private build overlay using
[models.example.json](relay/models.example.json). Caps are input, output and
cache read in that order. Every relay model ranks by estimated cost per request.
The legacy `request_cost` field is accepted for compatibility and ignored.
The relay estimates input from serialized bytes plus a message allowance,
uses the requested output limit, and assumes zero implicit cache hits.
The same workload determines both the cheapest variant within a provider
and the final order across providers. A snapshot can serve many requests,
but each request gets its own frozen selection.
Bind model constants, canonical names, route identities and spend limits to reviewed policy. Keep the alternate model
disabled unless its explicit safety-retention exception has been reviewed.
The dedicated model has a separate selector. Scope labels do not grant access.

Use `NewGate` with a trusted HTTP transport. It intersects account visibility,
model endpoint metadata and the ZDR feed. Pass an unprefixed exact model,
text messages and max_tokens to `Gate.Route`. Optional routing_limits can
only narrow the policy. Input sizing here is a byte-based estimate. Send
only Result.Wire, once, on your authenticated and metered transport. Do not
allow later rewriting or fallback. Validate Result.Accept and reconcile the
actual debit independently. Keep ambiguous responses held.

## MartLLM price observation

```sh
go run ./cmd/quotes publisher/model
```

Use a MartLLM model ID. This prints JSON lines from public metadata with a UTC
timestamp, or an explicit unavailable record and nonzero exit. The observer
accepts current offers with consistent per-token and per-million prices,
including cache reads. If both cache-write fields are absent, the observer
sets `write_unknown: true` and omits the write rate. A partial pair or
contradiction invalidates the quote. An explicit zero remains zero.
Use `martllm.Current` for complete quotes and `martllm.Observe` for history.
Neither uses an API key or sends prompts.

MartLLM supports [price ordering and input/output limits](https://martllm.com/docs/models-and-routing).
Its [offers](https://martllm.com/docs/offers) do not establish three independently
identifiable sellers at those rates. The API does not provide equivalent
cache-read ceilings, parameter checks or request-level retention controls.
Keep quotes separate from routing eligibility and billing.
