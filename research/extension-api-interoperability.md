# Extension gateway and Phoenix MCP interoperability

[Issue #188](https://github.com/fiztoz/uptime-phoenix/issues/188) separates per-user authorization, extension API forwarding, and Phoenix's own MCP tools. This investigation uses Phoenix v0.6.10, the Kafka and ECS commits linked below, and the receivers' actual Go SDK clients.

## What the receivers implement

| Receiver | Signed API calls | MCP behavior |
| --- | --- | --- |
| [ECS, 57c6cf3](https://github.com/fiztoz/ecs-phoenix-ext/blob/57c6cf3151b75082a03a229a277f9d42c1896511/internal/http/api_v1.go) | The receiver verifies a per-extension HS256 identity on its versioned REST and MCP endpoints. Its tests include an independently constructed [token vector](https://github.com/fiztoz/ecs-phoenix-ext/blob/57c6cf3151b75082a03a229a277f9d42c1896511/internal/identity/identity_test.go#L90). | The [HTTP SDK tests](https://github.com/fiztoz/ecs-phoenix-ext/blob/57c6cf3151b75082a03a229a277f9d42c1896511/internal/http/mcp_test.go) initialize, list and call read tools. |
| [Kafka, 04f30e2](https://github.com/fiztoz/kafka-phoenix-ext/blob/04f30e252634f6c9e0bfe3384917c87178a26edf/internal/http/api_v1.go) | The same identity convention supports reads and writes. Threshold changes require a write grant at the extension. | The [SDK tests](https://github.com/fiztoz/kafka-phoenix-ext/blob/04f30e252634f6c9e0bfe3384917c87178a26edf/internal/mcp/mcp_test.go#L307) find four tools with read scope and two additional threshold tools with write scope. |

The caller posts MCP messages even to list tools or read a monitor. Treating every POST as a write would prevent a read-only caller from using either extension. The gateway should recognize only the registered MCP endpoint for this exception, require an explicit header credential for POST, and issue a per-request identity with the intersection of the key scope and live grant. The receiver enforces that identity when listing **and** executing tools. Versioned REST mutations still require write access. [MCP HTTP transport](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports)

Both receivers expect issuer `uptime-phoenix`, their own catalog ID as audience, a decimal user ID as subject, and extension-local scopes `read` or `read write`. A 60-second token fits their five-minute maximum lifetime. The browser-launch ticket in #332 has a different issuer/receiver interaction and purpose. Keep browser launch, API signing, and Phoenix session credentials separate. [JWT Best Current Practices §§3.9–3.12](https://www.rfc-editor.org/rfc/rfc8725.html#section-3.9) · [Browser ticket issue](https://github.com/fiztoz/uptime-phoenix/issues/332)

## Deployment and transport decisions

- Resolve the upstream from the registered Kubernetes Service, namespace, port and base path. Forward the versioned programmatic API and explicitly registered MCP path. Keep the extension's HTML, dashboard login, cookies and redirects on its own ingress. Use Go's `ReverseProxy.Rewrite`, allowlist forwarded headers, and copy only programmatic response types. [Go reverse proxy](https://pkg.go.dev/net/http/httputil#ReverseProxy)
- Scope custom-port egress to the selected extension pods. On clusters enforcing NetworkPolicy both the source egress and destination ingress must permit the connection. A pod label selector in the same namespace suffices for the chart's co-installed Services. [Kubernetes NetworkPolicy](https://kubernetes.io/docs/concepts/services-networking/network-policies/)
- Use a distinct signing secret for each extension and keep secret material out of catalog responses. Offline Helm rendering cannot retrieve a prior secret with `lookup`. GitOps deployments should reference a pre-provisioned Kubernetes Secret and roll the consumers when its contents change. Generated secrets require an upgrade with cluster lookup. [Helm lookup](https://helm.sh/docs/chart_template_guide/functions_and_pipelines/#using-the-lookup-function) · [Kubernetes Secret updates](https://kubernetes.io/docs/tasks/inject-data-application/distribute-credentials-secure/)
- A Phoenix MCP endpoint can support clients that explicitly configure the Phoenix API-key header. Discoverable OAuth login entails additional authorization-server metadata and a separate token lifecycle. Document the supported client setup accurately. Every tool should apply the same live visibility predicate as REST and use secret-redacted views even for administrator-owned read keys. [MCP authorization](https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization) · [Phoenix monitor views](https://github.com/fiztoz/uptime-phoenix/blob/v0.6.10/internal/adapters/http/handlers/monitor.go#L226)
- Report the existing uptime statistic faithfully. Phoenix divides UP observations by effective check count after excluding maintenance, returning no percentage if the denominator is zero. An interval without checks must not be reported as outage time. [Uptime calculation](https://github.com/fiztoz/uptime-phoenix/blob/v0.6.10/internal/core/services/aggregate_service.go#L162)

## Reproducible dependency check

On December 6, 2026, each receiver passed the following tests with its pinned Go SDK v1.8.0. With temporary Go module files selecting v1.9.0, the same tests passed again. Both runs used Go 1.27.4 and `CGO_ENABLED=0`. These tests exercise the local receivers and SDK clients. End-to-end Phoenix authorization and the deployed Helm network path require their own checks. [Go SDK v1.9.0](https://github.com/modelcontextprotocol/go-sdk/releases/tag/v1.9.0)

| Receiver | Packages | Tests passing with each SDK version |
| --- | --- | --- |
| ECS | `./internal/identity ./internal/http` | `TestVerifyGoldenVector`, `TestMCPInitialize`, `TestMCPToolsFollowScopes`, `TestMCPToolCalls` |
| Kafka | `./internal/identity ./internal/mcp` | `TestVerifyRoundTrip`, `TestMCPInitialize`, `TestMCPToolsFollowScopes`, `TestMCPReadTools` |

To repeat the version comparison, copy the receiver's `go.mod` and `go.sum` to a temporary directory under matching names. Use `go mod edit -modfile=<copy>.mod -require=github.com/modelcontextprotocol/go-sdk@v1.9.0`, then run `go test -mod=mod -modfile=<copy>.mod -count=1 -run '<test-name-pattern>'` for the packages above.

## Gateway acceptance

The production gateway route and an unmodified ECS binary from `57c6cf3` ran on a private interface with a disposable SQLite database and a fresh per-extension signing key. A delegated user's `ext:storage:read` key successfully called REST `whoami`, initialized MCP, listed tools, and called `ecs_namespace_summary`. The test used an empty storage installation with no live Dell backend. The real receiver recorded the expected Phoenix subject and `api_key` kind. Separate streaming and independent HMAC-verifier tests cover response flushing and the signed identity contract.

To repeat with a local ECS fixture, configure its id as `storage`, base path as `/storage`, namespace as `fixture`, and use a fresh signing key. Set `PHOENIX_TEST_ECS_GATEWAY_ADDR` to its private IPv4 address and port and `PHOENIX_TEST_ECS_SIGNING_KEY` to the matching secret. Run `go test -race -count=1 -run '^TestRegisteredGatewayAuthAndDiscovery$' ./internal/adapters/http` in Phoenix. The test maps its two fixture Service names inside the test process. The SDK applies its localhost Host protection to a loopback listener, so the DNS-named Service fixture uses a private interface.
