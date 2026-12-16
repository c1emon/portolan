# Portolan

Publish a service hostname to a Caddy TLS ingress, Cloudflare public DNS, or an RFC 2136 authoritative DNS zone from a Kubernetes HTTPRoute, a local YAML file, Docker container labels, or a Nacos configuration item.

OxiDNS is deprecated and removed in this release. Old configurations fail at startup or are rejected on reload. [Upgrade and recovery](docs/publisher-contract.md#旧版本升级)

## Why use it?

When a Gateway gets a new virtual IP (VIP), Caddy can keep forwarding to the old address and internal DNS can keep returning it. Portolan watches the Gateway and updates the targets that depend on its address. Operators choose which sources can use each ingress, backend, and publication policy. Application owners can then publish a hostname through the source they already manage.

For example, in the Sea configuration, the owner of `blog.example.com` opts in by adding `portolan.clemon.icu/publish: "true"` to an HTTPRoute attached to the configured Gateway listener. Portolan uses the route's hostname and the Gateway's current addresses to plan the changes. [Example HTTPRoute](examples/sea/route.yaml)

## How it works

Each Agent reports a complete snapshot of its source. The source that declares a hostname can differ from the one that supplies its backend address. For example, a file can declare a hostname that points to a Gateway discovered in Kubernetes.

```mermaid
flowchart TD
    k["HTTPRoutes and Gateways"] --> a["Gateway API Agent"]
    f["Local YAML file"] --> b["File Agent"]
    n["Nacos configuration item"] --> c["Nacos Agent"]
    d["Docker labels via read-only proxy"] --> da["Docker Agent"]
    da --> ctl
    a --> ctl["Controller checks source permissions and ownership"]
    b --> ctl
    c --> ctl
    ctl --> plan["Compare desired and observed state"]
    plan --> mode{"Publication policy"}
    mode -->|Automatic| run["Execute eligible steps"]
    mode -->|Manual| confirm["Operator reviews and confirms a step"]
    confirm --> run
    run --> edge["Configure and verify Caddy SNI route"]
    edge -->|Sea policy requires verified ingress| pub["Publish Cloudflare CNAME"]
    run --> dns["Optional RFC 2136 private zone"]
```

### Update services without restarting the Agent

Edit the File Agent's [service document](examples/docker/services/services.yaml) to add a hostname or change a backend address or port. Leave the Agent configuration alone. The Agent opens the configured file at startup and polls it every 10 seconds by default. The [Docker Compose example](examples/docker/README.md#更新业务条目) sets `pollSeconds` to 5 and mounts the parent directory read-only so the Agent sees files replaced by rename. It reads one file, even when the directory contains several.

**Each valid document replaces the source's entire snapshot.** Keep all entries you still want, write the complete YAML to a temporary file in the same directory, then rename it over the original. Check `portolan status sources` and `portolan plan` to see what the Controller accepted and what it will publish. A File backend change also updates dependent Docker publications without changing their source version.

File and Nacos accept the same YAML format. If the file disappears, a Nacos read fails, or the YAML is invalid, the Agent logs the error and retries. The Controller retains the last accepted snapshot. To withdraw everything declared by that source, submit a valid document containing both `backends: []` and `publications: []`.

### How traffic reaches the service

The [optional Sea configuration](examples/sea/controller-private.json) gives the same hostname different DNS answers. Public clients resolve a CNAME pointing to the public ingress and connect through Caddy. Internal clients resolve the Gateway VIP and connect directly. The Gateway routes both requests to the application using the HTTPRoute.

```mermaid
flowchart LR
    public["Public client"] -.->|DNS lookup| cf["Cloudflare: CNAME to ingress hostname"]
    public -->|TLS to public ingress| caddy["Caddy"]
    caddy -->|Forward by SNI| gw["Gateway VIP"]
    internal["Internal client"] -.->|DNS lookup| dns["RFC 2136: Gateway A or AAAA"]
    internal -->|TLS to Gateway address| gw
    gw -->|HTTPRoute| app["Application Service"]
```

The example still publishes to Cloudflare. For a private network with Caddy and RFC 2136 only, follow the [private-only setup](examples/sea/README.md#仅使用内网目标).

## Quick start

For a prebuilt binary, [install a Debian, Ubuntu or FreeBSD package or extract a Linux archive](docs/installation.md). Run `portolan version` without configuration to check the release tag. In the examples below, use `portolan` in place of `./portolan` for a package installation.

Starting with v0.5.1, native packages include separate Controller and Agent services for systemd or FreeBSD rc.d. Both default to disabled and stay down after failure. Linux archives still contain only the executable. Before upgrading from v0.5.0 or a manual deployment, [check existing services, database paths and rollback steps](docs/installation.md#switching-and-rollback).

The Controller can serve several addresses with one API, authorization policy and state database. A single non-loopback address requires HTTPS on every listener. See the [listener examples and restart rules](docs/configuration.md#controller-listeners) and [deployment configuration reference](docs/configuration.md).

From the repository root, use Go 1.27.4 to build Portolan and run the local publication scenario. The tests exercise publication, repair of a changed ingress route, and withdrawal using temporary state and test doubles. They require no cluster or cloud credentials.

```sh
go build ./cmd/portolan
go test ./tests/integration -run 'TestExampleAssembly|TestSeaLifecycle|TestWatchToPeriodicRepairAndWithdrawal' -count=1
```

To connect a live environment, choose a source guide. The Controller, Agents, and management CLI share the same binary. Give the Controller and each Agent a separate persistent database.

| Source | Guide |
| --- | --- |
| Kubernetes Gateway API | [Sea deployment](examples/sea/README.md) covers RBAC, Gateway listener bindings, target setup, and credentials. |
| Local YAML file | [File and Sea](examples/file/README.md) shows how to define a static backend, reference a Gateway from another source, and transfer hostname ownership. |
| Nacos 3.x | [Nacos source](examples/nacos/README.md) covers configuration coordinates, read credentials, source permissions, and diagnostic logs. |
| Docker Engine | [Docker source](examples/docker/README.md) covers explicit hostnames, Traefik HTTP rules, a separate File Agent for the ingress, and the default 24-hour removal grace period. |

Upgrade the Agent, Controller and CLI together. Format 3 requires explicit collections and independent backend grants. Only Gateway API Agents require a nonempty `gatewayBackends` mapping. Back up state and follow the [migration procedure](docs/publisher-contract.md#协同升级与退役) before changing versions.

For Sea, configure the target addresses and credentials as described in the guide. Set the publication policy's `mode` to `manual` if you want to review changes before applying them. Start the Controller and Agent in separate terminals.

```sh
./portolan controller examples/sea/controller.json
```

```sh
./portolan agent examples/sea/agent.json
```

With `PORTOLAN_ADMIN_TOKEN` set in the management terminal, inspect the plan. It shows the observed target state, proposed steps, and confirmation values.

```sh
export PORTOLAN_URL=http://127.0.0.1:9080
./portolan plan
```

### Controller status

Use the same administrator token and URL for read-only queries. These commands return the last known control-plane state without contacting publishers. They do not check application health.

```sh
./portolan status
./portolan status sources
./portolan status targets
./portolan status failures
```

The overview reports the last reconciliation, pending operations and confirmations. Sources show the accepted version, last contact and waiting count. A repeated version refreshes contact time. Targets show their last observation and consecutive failures. A null timestamp means unknown, including after restart. Silence alone does not withdraw a declaration.

For example, a failed write can appear in the failures list as follows.

```json
{"Target":"edge","Object":"edge/blog.example.com/SNI/0","Owner":"sea","Backend":"sea-gateway","Stage":"write","Outcome":"not written","Reason":"repair write permission and confirm a new plan","Recovery":"repair_permission","Count":1,"ObservedAt":"2026-12-12T09:00:00Z","NextRetry":null}
```

Restore write access and review a new plan before explicitly confirming the step. An ordinary read cannot prove write access. For failures with `Recovery: backoff`, `NextRetry` is the earliest retry time. The next reconciliation may run later. See the [recovery guide](docs/publisher-contract.md#故障处理).

A successful status query exits zero even with unresolved problems. Check `Overview.Result` and `Overview.Problems` before treating a run as complete. Authentication, transport or invalid responses produce a nonzero exit code.

### RFC 2136 DNS target

The [manual example](examples/rfc2136/README.md) publishes a dual-stack service and an alias. Configure one authoritative IN zone per target. Pre-create a unique read-only `_portolan-id.<zone>` TXT record for each view. Grant the HMAC-SHA256 TSIG key updates to the selected business names and types and to their TXT markers under `_portolan.<zone>`. Keep other TXT records read-only. Use a protected network. TSIG authenticates DNS over TCP without encrypting it.

- Choose backend or platform addresses, or a CNAME below the zone apex. Set TTL to 1–2147483647 seconds (default 60). Omit `proxied`. Each RRset shares one TTL, so changing it requires all members to be managed. Review the entire group before running `portolan apply <confirmation>` once.
- Use `portolan adopt <confirmation>` to attach a marker to a selected manual member. A matching address alone gives no ownership. Review the next plan separately for business changes.
- To replace addresses with a CNAME, withdraw the addresses first and verify that the owner is empty, including other record types. Plan for an outage between steps. For retirement, keep the old connection, key and database until pending writes are resolved and all managed records have been withdrawn.

Verification covers only authoritative readback on the configured writer. It does not check replicas or client caches. The tested Technitium conditional forwarder lacks authoritative evidence. See the [interoperability results](docs/rfc2136-acceptance.md) and [ownership and recovery rules](docs/publisher-contract.md#rfc-2136-权威区域).

### CNAME targets from File and Nacos

File and Nacos can declare a CNAME target for each hostname when the Controller policy allows `record: {mode: cname, source: declaration}`. A policy with a fixed target keeps that target. See the [File policy](examples/file/controller-alias.json) and [example declarations](examples/nacos/aliases.yaml).

| Declaration | What Portolan publishes |
| --- | --- |
| `cname` only | A DNS alias. The target can be external and needs no managed backend. |
| Add `requireBackend: true` | A DNS alias once the target is published as a direct service on the same ingress and DNS view. |
| Also add `inheritRoute: true` | A separate Caddy SNI route that follows the service backend, then the DNS alias after route verification. |

Route inheritance requires permission to use the backend and a DNS policy that depends on the Caddy target. Provide a certificate covering the alias and configure the downstream service to accept its hostname. See the [cross-source example](examples/nacos/README.md#跨来源别名).

Back up the databases and upgrade the Controller before the Agents. Older versions refuse databases that have persisted alias declarations. Review [authorization and rollback](docs/publisher-contract.md#来源指定-cname) before enabling this feature.

### Container image

To run the Gateway API Agent in Kubernetes and connect it to an existing HTTPS Controller, use the [Kustomize example](examples/kustomize/gateway-agent/README.md).

On pushes to `main` or a `v*` tag, GitHub Actions runs `go test ./...`. After the tests pass, it builds and publishes the image for Linux amd64 and arm64 as `ghcr.io/c1emon/portolan:main` or with the matching Git tag, respectively.

Pass the role and config path as container arguments, for example `controller /config/controller.json` or `agent /config/agent.json`. Mount the configuration at `/config` and a separate writable volume at `/data` for each instance. Relative paths resolve under `/data`. The process runs as UID and GID 65532.

Supply the credential environment variables referenced by the config. When the Agent connects across a container network, configure the Controller with a reachable listener and TLS certificate and key. Set the Agent's Controller URL to the matching HTTPS address.

## Development and further reading

- Run `go test ./...` for the full test suite. [Local integration test coverage](examples/sea/README.md#本地验收使用的组件)
- [Docker and File acceptance tests](docs/docker-acceptance.md) covered Traefik discovery, backend changes, Engine identity checks, and withdrawal with Caddy and Technitium.
- [File CNAME acceptance tests](docs/controller-acceptance.md#来源声明-cname) covered all three alias modes, route migration, and interrupted DNS writes on an isolated VM with Caddy and Technitium.
- [Private-network reconciliation tests](docs/controller-acceptance.md) covered 20 hostnames, 80 HTTPS probes, target outages, interrupted writes and credential rotation with Gateway API, Caddy and an RFC 2136 primary zone. This run excluded Cloudflare.
- The historical Sea and Nacos 3.2.4 deployment test verified IPv4 and IPv6 HTTPS through Caddy and the Gateway, internal DNS answers, and the creation, update, and withdrawal of authoritative Cloudflare CNAME records. [Deployment test results](docs/nacos-acceptance.md)
- For ownership, adoption, and recovery after partial writes, see the [project requirements](docs/requirements.md) and [publisher contract](docs/publisher-contract.md).
- [Controller framework reuse options](docs/controller-framework-options.md) records open questions about scheduling, retries, Kubernetes caching, and DNS planning.
