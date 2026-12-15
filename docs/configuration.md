# Portolan deployment configuration

Run one Controller and one Agent per source. Each process needs its own persistent database. The tables below describe the current implementation. Defaults apply when a field is omitted. Example values such as `one-docker` and `docker-one` are deployment choices.

| Deployment task | Parameters | Working example |
| --- | --- | --- |
| Start a process or connect the CLI | [Commands and environment](#commands-and-environment) | [Docker Compose](../examples/docker/compose.yaml) |
| Configure an Agent | [Common fields](#agent) | [File Agent](../examples/docker/file.json) |
| Edit hostnames, addresses, and ports | [File and Nacos YAML](#file-and-nacos-yaml) | [Service document](../examples/docker/services/services.yaml) |
| Discover containers | [Docker settings](#docker-agent) and [labels](#container-labels) | [Docker Agent](../examples/docker/agent.json) |
| Read a remote configuration item | [Nacos settings](#nacos-agent) | [Nacos Agent](../examples/nacos/agent.json) |
| Watch Kubernetes routes | [Gateway API settings](#gateway-api-agent) | [Gateway API Agent](../examples/sea/agent.json) |
| Authorize sources | [Controller](#controller) and [bindings](#backend-ownership-and-bindings) | [Docker and File Controller](../examples/docker/controller.json) |
| Select publishers and credentials | [Policies and targets](#policies-and-targets), [DNS options](#dns-options), [connections](#publisher-connections) | [Three publishers](../examples/sea/controller-private.json) |
| Roll out changes | [Reload and verification](#reload-and-verification) | [Recovery guide](publisher-contract.md) |

## Commands and environment

| Command | Arguments and effect |
| --- | --- |
| `portolan controller CONFIG` | Path to the Controller JSON file. Starts the API and reconciliation loop. |
| `portolan agent CONFIG` | Path to one Agent JSON file. Starts the selected provider. |
| `portolan status [SECTION]` | Use `sources`, `targets` or `failures` to read the last known state. Omit the section for an overview. |
| `portolan plan` | Inspect proposed changes, issues, and confirmation values. |
| `portolan apply CONFIRMATION` | Apply the selected change from the current plan. |
| `portolan adopt CONFIRMATION` | Accept management of the selected existing object. |
| `portolan resolve-unowned CONFIRMATION` | Release the local reservation for a withdrawn, unowned operation only after confirming the request has finished. This does not write to the target. |
| `portolan transfer ENTRY FROM TO` | Transfer ownership of `entrance/hostname` between source IDs, for example `edge/app.example.com one-file one-docker`. |

Configuration fields ending in `Ref`, plus `adminCredential` and the values of `sourceCredentials`, hold **environment variable names**. Supply nonempty values to the processes that use them. The management CLI reads two fixed names. The other credential names below come from the examples.

| Variable | Used by | Value |
| --- | --- | --- |
| `PORTOLAN_URL` | Management CLI | Controller base URL, for example `https://portolan.example.com`. |
| `PORTOLAN_ADMIN_TOKEN` | Management CLI and example Controller | Administrator token. Keep it separate from all source tokens. |
| `PORTOLAN_IMAGE` | Docker Compose example | Image reference shared by both Agents. Use a build containing the providers you configure. |
| `PORTOLAN_DOCKER_TOKEN`, `PORTOLAN_FILE_TOKEN` | Docker Compose and Controller | Two distinct source tokens. Each Agent gets only its own token. Compose requires both variables even when starting one service. |
| `PORTOLAN_SEA_TOKEN`, `PORTOLAN_NACOS_SOURCE_TOKEN` | Corresponding Agent and Controller | One reporting token per source. |
| `NACOS_READ_USER`, `NACOS_READ_PASSWORD` | Nacos Agent | Credentials for reading the selected Nacos item. |
| `CF_DNS_TOKEN` | Controller | Cloudflare API token for the configured zone. |
| `PORTOLAN_PRIVATE_TSIG` or `PORTOLAN_DNS_TSIG` | Controller | Base64 TSIG secret named by the selected RFC 2136 connection. |
| `SSL_CERT_FILE` | Linux clients using a private CA | Optional path to a mounted PEM trust bundle. Include the CAs needed by all HTTPS endpoints used by that process. |

### Shared conventions

- Use one JSON document per process. Unknown fields, duplicate keys including case variants, and trailing documents are rejected. Use the spelling shown in the tables. Paths resolve relative to the process working directory. The container image runs as UID/GID 65532 in `/data`.
- A **logical ID** uses lowercase ASCII letters, digits, hyphens and dots. Each dot-separated label must start and end with a letter or digit, with at most 63 characters per label and 253 overall. The same syntax applies to concrete hostnames. Omit the trailing dot.
- For HTTP base URLs use HTTPS, except that HTTP is accepted on loopback. Omit embedded credentials, query strings, fragments, and the trailing slash. Inside a container, loopback refers to that container's network namespace.

## Agent

These fields are at the root of the Agent JSON file. Include only the settings for the selected provider.

| Field | Type | Required or default | Meaning |
| --- | --- | --- | --- |
| `source` | string | Required | Stable logical ID matching a key in the Controller's `sourceCredentials`. |
| `provider` | string | `gateway-api` | One of `gateway-api`, `file`, `docker`, `nacos`. Set it explicitly for new deployments. |
| `controller` | URL | Required | Reachable Controller base URL. The Agent appends `/snapshot`. |
| `credentialRef` | string | Required | Name of the environment variable holding this source's reporting token. Its value must match the Controller's copy. |
| `database` | path | Required | Writable bbolt file, for example `/data/file.db`. Preserve it across restarts. Never share it with another source or the Controller. |
| `pollSeconds` | integer | File and Nacos 10, Docker 60 | Positive whole seconds between polls. All three read immediately at startup. Omit for Gateway API. |
| `path` | path | File only, required | One regular YAML file. The Docker example reads `/config/services/services.yaml` every **5 seconds**. |
| `docker` | object | Docker only, required | [Engine, discovery and removal settings](#docker-agent). |
| `nacos` | object | Nacos only, required | [Connection and item coordinates](#nacos-agent). |
| `kubeconfig`, `namespaces`, `gatewayBackends` | See below | Gateway API only | [Cluster access and watch scope](#gateway-api-agent). |

## File and Nacos YAML

Both providers read one complete YAML document. In the [Compose example](../examples/docker/compose.yaml), edit `examples/docker/services/services.yaml` on the host. The read-only directory mount makes an atomic replacement visible inside the container. Only the file named by `path` is read.

| Field | Type | Required or default | Example and behavior |
| --- | --- | --- | --- |
| `backends` | list | Optional when publications exist | Definitions owned by this source. Omitting the list removes its previous definitions. |
| `backends[].name` | string | Required | Unique logical ID such as `docker-one`. The Controller must assign this ID to the source. |
| `backends[].addresses` | string list | Required, nonempty | IPv4 or IPv6 literals without a port or zone suffix. Addresses are normalized, sorted and deduplicated. |
| `backends[].port` | integer | Caddy target port | Upstream TCP port, 1–65535. DNS address records use only the IP addresses. |
| `publications` | list | Optional when backends exist | Hostnames declared by this source. Omitting the list withdraws its previous declarations. |
| `publications[].hostname` | string | Required | Unique concrete hostname such as `wiki.app.example.com`. |
| `publications[].backend` | string | Binding's `defaultBackend` | Authorized backend ID. Another source can own the backend. |
| `publications[].policy` | string | Binding's `defaultPolicy` | Authorized policy ID. |

For example, the following file supplies the shared ingress and declares one static hostname. Replace the documentation address with a reachable upstream.

```yaml
backends:
  - name: docker-one
    addresses: [192.0.2.25]
    port: 8443
publications:
  - hostname: wiki.app.example.com
    backend: docker-one
```

**Keep all entries you want to retain.** A valid document replaces the full source snapshot. To clear everything, explicitly set both `backends: []` and `publications: []`. A missing file, unreadable item, empty document, or invalid entry prevents submission of the entire document. The previous accepted snapshot remains in effect.

## Docker Agent

Fields below are relative to the `docker` object. Use a dedicated read-only proxy for one Engine. The [proxy example](../examples/docker/haproxy.cfg) allows GET requests to `/v1.44/info`, `/v1.44/containers/json` and `/v1.44/events`. Keep the proxy on an isolated network and pass the complete container list, including stopped containers.

| Field | Type | Required or default | Meaning |
| --- | --- | --- | --- |
| `endpoint` | string | Required | `tcp://socket-proxy:2375`. Plain HTTP over TCP, port 1–65535. No credentials, path, query or fragment. |
| `traefik.enabled` | boolean | `false` | Discover HTTP routers from container labels. The Docker example enables this. |
| `traefik.entryPoints` | string list | Required when enabled | Nonempty allowlist, for example `["public"]`. A router must explicitly list at least one matching entry point. |
| `traefik.requireTLS` | boolean | `false` | When true, require an explicit router label `tls=true`. |
| `removal.mode` | string | `grace` | `grace` expires absent services after confirmed absence. `retain` keeps them until they return or are explicitly disabled. |
| `removal.gracePeriod` | duration string | `24h` | Positive Go duration, for example `30m` or `24h`. Also validated if supplied in retain mode. Switching back to grace starts at zero. |

Events trigger a full scan. The Agent checks the Engine ID before and after listing containers. A different or unavailable ID blocks reporting. Give a replacement Engine a new source, token and database, then transfer ownership. Only consecutive successful scans count toward expiry, up to one polling interval per scan. A restart or failed scan interrupts the clock.

### Container labels

Label values are strings. Quote boolean values in Compose YAML. Choose explicit hostnames or Traefik discovery for each service.

| Label | Required or default | Meaning |
| --- | --- | --- |
| `portolan.enable` | `"true"` to opt in | Set `"false"` on every replica of the same identity to remove its contribution immediately. Removing the label from a managed service leaves its contribution unconfirmed. |
| `portolan.id` | Compose project and service, then standalone container name | Optional stable ID. Start with an ASCII letter or digit, then use letters, digits, dots, underscores or hyphens. Only replicas of the same Compose service may share an ID. |
| `portolan.hostnames` | Optional | Comma-separated concrete hostnames. ASCII case is normalized, surrounding whitespace trimmed and duplicates removed. Works without Traefik. Mutually exclusive with `portolan.routers`. |
| `portolan.routers` | All eligible routers | Comma-separated router names. Every selected router must exist and pass the filters. Neither list accepts empty items. |
| `portolan.backend` | Binding's `defaultBackend` | Logical backend ID. For shared names, an omitted reference and an explicit reference are distinct even if they resolve to the same backend. |
| `portolan.policy` | Binding's `defaultPolicy` | Logical policy ID. The same shared-name rule applies. |
| `traefik.enable` | `"true"` for discovery | Required for the Traefik path only. |
| `traefik.http.routers.<name>.entrypoints` | Required for eligibility | Comma-separated entry points, for example `public,private`. |
| `traefik.http.routers.<name>.tls` | Conditional | Must be `"true"` when `requireTLS` is enabled. |
| `traefik.http.routers.<name>.rule` | Required for selected routers | Single-argument `Host`, `Path` and `PathPrefix` with parentheses, AND and OR. Every satisfiable branch must constrain the hostname. Maximum 8192 bytes and 32 nested groups. |

While contributions remain, conflicting references or a lack of ready contributors move a previously reported hostname to Waiting. If references agree, one ready contributor is sufficient. Removing the last contribution withdraws the hostname. See [Docker examples and migration steps](../examples/docker/README.md) for rule syntax and safe identity changes.

## Nacos Agent

Set `provider` to `nacos`. All fields below are required strings inside `nacos`. The selected Nacos 3.x item must contain the [same YAML as File](#file-and-nacos-yaml).

| Field | Example | Meaning |
| --- | --- | --- |
| `url` | `https://nacos.example.net/nacos` | Base URL including the deployment's context path. The Agent appends the v3 login and configuration paths. |
| `namespaceId` | `public` | Namespace ID. Specify it even for the public namespace. |
| `groupName` | `PORTOLAN` | Configuration group. |
| `dataId` | `services.yaml` | ID of one configuration item. |
| `usernameRef` | `NACOS_READ_USER` | Environment variable holding the read account name. |
| `passwordRef` | `NACOS_READ_PASSWORD` | Environment variable holding its password. Neither Nacos credential reference may reuse the Agent's `credentialRef`. |

## Gateway API Agent

These are top-level Agent fields. The provider watches Kubernetes resources and performs a periodic full refresh every 30 seconds. Configure cluster access as shown in the [Kustomize deployment](../examples/kustomize/gateway-agent/README.md).

| Field | Type | Required or default | Meaning |
| --- | --- | --- | --- |
| `kubeconfig` | path | Optional | Explicit client configuration. If omitted, use Kubernetes client defaults, including in-cluster credentials where available. |
| `namespaces` | string list | All namespaces | Unique namespace names for HTTPRoute discovery. **An explicit empty list selects no routes** and can withdraw previous declarations. Gateway tracking remains active. |
| `gatewayBackends` | string map | Required, nonempty | Backend ID to `namespace/name`, for example `{"sea-gateway":"gateway/public"}`. Each Gateway can appear only once. Match the Controller's `backendSources`. |

| HTTPRoute annotation | Default | Meaning |
| --- | --- | --- |
| `portolan.clemon.icu/publish` | Excluded | Use the string `"true"` to opt in. The Agent reads concrete hostnames and eligible Gateway parent associations. |
| `portolan.clemon.icu/policy` | Binding's `defaultPolicy` | Optional authorized policy ID. The Gateway mapping supplies the backend. |

## Controller

Start from the [Docker and File example](../examples/docker/controller.json) or the [Gateway API example with private DNS](../examples/sea/controller-private.json). Replace example addresses, credentials and target identities. Both examples listen on loopback. Remote Agents need a reachable HTTPS endpoint.

| JSON field | Type | Required or default | Meaning |
| --- | --- | --- | --- |
| `listen` | string or nonempty string array | Required | One or more distinct API bind addresses in `host:port` form. See [Controller listeners](#controller-listeners). |
| `cert` | path | Required for TLS | PEM server certificate chain. Omit both TLS fields for loopback HTTP. |
| `key` | path | Required for TLS | Matching PEM private key readable by the Controller. |
| `database` | path | Required | Persistent writable bbolt file for accepted snapshots, ownership, inventory and recovery. |
| `adminCredential` | string | Required | Name of the environment variable containing the administrator token. |
| `sourceCredentials` | string map | One per reporting source | Source ID to token environment variable name. Backend providers also need credentials. All resolved source and administrator tokens must be distinct. |
| `platform.backendSources` | object | One per authorized backend | Assigns each backend to its only address provider. |
| `platform.bindings` | array | One per publication scope | Grants the right to declare names and reference backends and policies. A source that only defines backends can omit its publication binding. |
| `platform.targets` | object | One per publisher instance | Target ID to publisher type and defaults. |
| `platform.policies` | object | One per policy | Policy ID to execution mode and target options. |
| `connections` | object | One per configured target | Use the same target IDs as `platform.targets`. Keep credentials here via references. |

### Controller listeners

Keep `"listen": "127.0.0.1:9080"` for a single local endpoint. For dual-stack HTTP on a host with IPv6 loopback, replace that field with `"listen": ["127.0.0.1:9080", "[::1]:9080"]`. HTTP requires every host to be a loopback IP or `localhost`, every actual bound address to be loopback, and both TLS fields to be absent.

For a local endpoint and a private network endpoint, merge these top-level fields into the Controller configuration. Replace the example IP with an address assigned to the host.

```json
{
  "listen": ["127.0.0.1:9443", "192.0.2.10:9443"],
  "cert": "/etc/portolan/server.crt",
  "key": "/etc/portolan/server.key"
}
```

One matching PEM pair enables HTTPS on **all** addresses, including loopback. Use HTTPS in Agent URLs and `PORTOLAN_URL`, with a trusted certificate covering the names or IPs clients use. Wildcards such as `:9443`, `0.0.0.0:9443` and `[::]:9443` always require TLS. Before upgrading, remove any lone key on a loopback-only HTTP setup or supply its matching certificate. An incomplete, unreadable or mismatched pair prevents startup.

Every address shares the API, credentials, state and one reconciliation loop. The Controller validates TLS and binds every address before opening its database or contacting targets. A failed bind releases all listeners. A listener failure during operation stops the group.

Only the top-level `listen` accepts an array. Keep each Caddy connection's `listen` as a string. Blank entries and duplicate address strings are invalid. Reordering addresses or switching between a string and its one-element array allows other valid changes to reload. Changing the address set or TLS paths rejects the entire reload. Restart to apply those changes. Before rolling back to a single-address release, restore a string and point clients at that endpoint.

### Backend ownership and bindings

A source that **defines** a backend supplies its addresses. A source that **references** the backend needs permission to select it. For instance, `one-file` can define `docker-one` while `one-docker` declares the hostnames that use it.

| Field under `platform` | Type | Required or default | Meaning |
| --- | --- | --- | --- |
| `backendSources.<id>.source` | string | Required | Source ID authorized to define this backend, for example `one-file`. |
| `backendSources.<id>.gateway` | string | Gateway API only | Exact `namespace/name` from the owning Agent's `gatewayBackends`. Omit for File and Nacos. |
| `bindings[].source` | string | Required | Reporting source ID. The combination of source, gateway and listener must be unique. |
| `bindings[].gateway` | string | Gateway API only | Gateway `namespace/name`. Supply together with `listener`. |
| `bindings[].listener` | string | Gateway API only | Listener name, for example `app-https`. Omit both Gateway fields for other providers. |
| `bindings[].entrance` | string | Required | Logical ingress ID. Ownership uses `entrance/hostname`. Sources participating in a transfer need the same entrance. |
| `bindings[].allowedDomains` | string list | Omitted allows all names at this binding | `[]` denies all declarations. `null` is invalid. Use `["app.example.com","*.app.example.com"]` for the base name and all descendant levels. The wildcard alone excludes the base name. Target zone checks still apply. |
| `bindings[].defaultBackend` | string | Required | Backend ID used when a declaration omits its reference. Must appear in `allowedBackends`. |
| `bindings[].allowedBackends` | string list | Required | IDs defined in `backendSources` that this scope may reference. |
| `bindings[].defaultPolicy` | string | Required | Policy ID used when omitted. Must appear in `allowedPolicies`. |
| `bindings[].allowedPolicies` | string list | Required | Allowed IDs from `platform.policies`. |

### Policies and targets

Fields below are relative to `platform`. Target IDs, policy IDs and backend IDs follow the [logical ID rules](#shared-conventions).

| Field | Type | Required or default | Meaning |
| --- | --- | --- | --- |
| `targets.<id>.type` | string | Required | `caddy`, `cloudflare` or `rfc2136`. The retired `oxidns` type is rejected. |
| `targets.<id>.port` | integer | Caddy only, required | Default upstream port, 1–65535. A backend's explicit port takes precedence. The Caddy listener is configured separately. |
| `targets.<id>.zone` | string | DNS only, required | Authoritative zone name, for example `example.com`. The hostname must equal or fall below this zone. |
| `targets.<id>.view` | string | Required for RFC 2136 | Nonblank DNS view identifier, for example `internal`. The connection selects the actual writer. |
| `targets.<id>.defaults` | object | Optional | Shared [DNS options](#dns-options) for this target. Omit for Caddy. |
| `policies.<id>.mode` | string | Required | `auto` executes eligible changes. `manual` requires explicit confirmation. |
| `policies.<id>.retired` | boolean | `false` | Set to `true` to withdraw the policy's managed publications. Retain mode, connections and credentials until cleanup completes. |
| `policies.<id>.targets` | object | Nonempty for active policies | Map from target ID to options. Use `{}` for Caddy or to inherit all DNS defaults. A policy can select DNS alone. |

### DNS options

Use these fields in `platform.targets.<id>.defaults` or `platform.policies.<policy>.targets.<id>`. Overrides apply per field. Supplying `record` replaces the **entire** record object. An empty `dependsOn` inherits the default dependency.

| Field | Type | Required or default | Meaning |
| --- | --- | --- | --- |
| `record.mode` | string | Required after merging | `address` generates A and/or AAAA from the IP family. `cname` generates a single alias. |
| `record.source` | string | Address mode only, required | `backend` follows the resolved backend IPs. `platform` uses a fixed address list. |
| `record.addresses` | string list | Required for `platform` | Nonempty IPv4/IPv6 literals without ports or zone suffixes. Omit for `backend` and CNAME. RFC 2136 rejects IPv4-mapped IPv6 literals. |
| `record.target` | string | CNAME only, required | Concrete hostname distinct from the published name. RFC 2136 cannot publish a CNAME at the zone apex. Omit `source` and `addresses` for CNAME. |
| `ttl` | integer, seconds | Cloudflare 1, RFC 2136 60 | Cloudflare accepts 1 (automatic) or 60–86400. Proxied records require 1. RFC 2136 accepts 1–2147483647. |
| `proxied` | boolean | Cloudflare only, `false` | Enable Cloudflare proxying. Omit entirely for RFC 2136, even when false. |
| `dependsOn` | string | No dependency | ID of a Caddy target selected by the same policy. The dependent DNS publication waits for ingress verification. |

### Publisher connections

Set each field under `connections.<target-id>`. Use the row matching the target type. The same field name can mean different things for different publishers.

| Publisher | Field | Required or default | Meaning |
| --- | --- | --- | --- |
| Caddy | `url` | Required | Admin API base URL, for example `http://127.0.0.1:2019`. |
| Caddy | `server` | Required | Layer 4 server key, for example `edge`. |
| Caddy | `identity` | Required | Expected server `@id`. Must match the live server. |
| Caddy | `listen` | Required | Expected member of the server's listen array, for example `:443`. |
| Caddy | `insert` | Append | Zero-based insertion position for new routes. Use a nonnegative integer. Unsafe or out-of-range positions block publication. |
| Caddy | `credentialRef` | Optional | Environment variable containing the Admin API bearer token. |
| Cloudflare | `zoneID` | Required | Cloudflare zone ID corresponding to the target zone. |
| Cloudflare | `credentialRef` | Required | Environment variable holding the zone API token. |
| RFC 2136 | `server` | Required | Authoritative writer with TCP port, for example `192.0.2.53:53` or `[2001:db8::53]:53`. |
| RFC 2136 | `keyName` | Required | HMAC-SHA256 TSIG key name, for example `private.example.com.`. |
| RFC 2136 | `identity` | Required | Expected single TXT value at `_portolan-id.<zone>`. Use 1–255 ASCII letters, digits, dots, underscores or hyphens. |
| RFC 2136 | `credentialRef` | Required | Environment variable containing a nonempty standard Base64 secret without line breaks. |

For RFC 2136, pre-create the identity TXT and grant the key update rights for business records and their ownership markers under `_portolan.<zone>`. Keep the identity read-only. See the [authoritative DNS example](../examples/rfc2136/README.md) and [publisher contract](publisher-contract.md).

## Reload and verification

| Change | When it takes effect | Deployment action |
| --- | --- | --- |
| File business entries | Next successful poll | Write the complete YAML to a temporary file in the same directory, check read permissions, then rename it over the configured file. Keep the mounted directory in place. No process restart is needed. |
| Nacos business entries | Next successful poll | Publish the complete YAML to the configured item. Deleting the item leaves the last accepted snapshot in place. |
| Docker labels | Container event or periodic scan | Recreate affected containers with the new labels. Keep stable IDs and make replicas agree. |
| Agent JSON settings | Checked every 3 seconds | A changed configuration must pass validation and synchronize. Changing `source` or `database` requires restart. Give Docker its own source and database when switching providers. |
| Controller JSON settings | Checked during reconciliation, normally every 5 seconds | Invalid candidates leave the previous configuration active. Changing `listen`, `database`, `cert` or `key` requires restart. Restart to load replacement certificate files at unchanged paths. |
| Container mounts or environment | Container creation | Recreate the affected container with the same state volume. Updating an environment file alone cannot change a running process's environment. |

The Docker example mounts the **business directory** and binds the Agent JSON files individually. When replacing a single-file bind mount by rename, recreate that container to pick up the new file. For the migration from the older service-file mount, see the [Compose guide](../examples/docker/README.md).

After a change, run `portolan status sources` to check version, last contact and Waiting count. Equivalent snapshots can refresh contact time without incrementing the version. Run `portolan plan` to check authorization and target actions, then verify the actual endpoint and DNS answers. A snapshot acknowledgement confirms receipt only.
