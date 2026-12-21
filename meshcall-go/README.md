<!-- mc:block id="pkg.go.overview" -->
# MeshCall for Go

**English** | [简体中文](./README.zh-CN.md)

`github.com/t4wefan/meshcall/meshcall-go` is the full-stack Go runtime for [MeshCall](../README.md): typed services, clients, and managed local Routers speaking `meshcall/1`, interoperating with Python, TypeScript, Swift, and JVM runtimes and passing the shared conformance suite (`meshcall-router/conformance`).

| Dimension | Capability |
| --- | --- |
| **Go version** | Go `1.26.0`+ (`go.mod` requires `go 1.26.0`) |
| **Role** | Full-stack: Client, Server, and managed `LocalRouter` subprocess |
| **Dependencies** | `github.com/coder/websocket`, `github.com/Microsoft/go-winio`, `golang.org/x/sys` |
| **Transports** | `ws://`, `wss://`, `http://`, `https://`, `unix://`, `pipe://`, and Direct WebSocket server/client |
| **Security, tunnels, and HA** | Static credentials, dynamic `CredentialSource`, tunnels, Noise E2E (`Noise_NK_25519_AESGCM_SHA256`, `Noise_IK_25519_AESGCM_SHA256`, `Noise_IKpsk2_25519_AESGCM_SHA256`), and automatic cluster `meshcall.router.v1.Endpoints/list` failover |
| **Codegen and observability** | `meshcall generate --language go` (single-file `client.go`); structured `slog` logging and interceptors (no built-in OpenTelemetry package) |
<!-- /mc:block -->

<!-- mc:block id="pkg.go.install" -->
## Installation

Requires Go `1.26` or newer:

```bash
go get github.com/t4wefan/meshcall/meshcall-go
```

Because `meshcall-go` lives in a monorepo subdirectory, Go module tags carry the directory prefix (`meshcall-go/vX.Y.Z`). Pin a release with:

```bash
go get github.com/t4wefan/meshcall/meshcall-go@vX.Y.Z
```

To install the MeshCall coding-agent skill into your repository, run `meshcall init` (see [meshcall-router](../meshcall-router/README.md)).
<!-- /mc:block -->

<!-- mc:block id="pkg.go.service-di" -->
## Services, dependency injection, and `LocalRouter`

### Struct schemas and `ServiceMeta`

Request, response, and stream item types are Go structs. JSON Schema is derived from struct fields: `json` tags name properties, `"-"` omits a field, fields are required unless they are pointers or tagged `omitempty`, and `doc:"…"`, `enum:"a,b"`, and `default:"<json>"` attach descriptions, enums, and defaults. Servers validate incoming requests before calling your handler; clients validate received responses.

Embed `meshcall.ServiceMeta` in a struct to define a service without registration boilerplate. Use the `name:"..."` struct tag (without a version segment, `.v0` is appended); `ServiceMeta` also accepts `description:"..."`, `targeted:"true"`, `balance:"round_robin|least_inflight|random|disabled|sticky:<field>"`, and `module:"..."`.

```go
package main

import (
	"context"
	"iter"

	meshcall "github.com/t4wefan/meshcall/meshcall-go"
)

type Database struct{}

func (db *Database) Save(path, content string) int { return len(content) }

type CallerID string

var (
	dbDep = meshcall.Dependency(func(ctx context.Context) (*Database, func(), error) {
		return &Database{}, func() {}, nil
	})
	callerDep = meshcall.Meta[CallerID]("x-user-id", meshcall.WithMetaRequired())
)

type FileStat struct {
	Path string `json:"path" doc:"Saved file path."`
	Size int    `json:"size" doc:"Byte length written."`
}

type LogLine struct {
	Line string `json:"line"`
}

type Workspace struct {
	meshcall.ServiceMeta `name:"workspace.v1" description:"Remote workspace."`
}

// Write a file and return its updated stat.
// @idempotent
func (w *Workspace) WriteFile(ctx context.Context, path, content string, db *Database, caller CallerID) (FileStat, error) {
	return FileStat{Path: path, Size: db.Save(path, content)}, nil
}

// Stream lines from a file.
// @readonly
func (w *Workspace) TailFile(ctx context.Context, path string, lines int) iter.Seq2[LogLine, error] {
	return func(yield func(LogLine, error) bool) {
		yield(LogLine{Line: path}, nil)
	}
}
```

Reflected method rules:

- The first parameter after the receiver must be `context.Context` or `*meshcall.Context`.
- Exported Go method names convert to `snake_case` wire names; ordinary parameters become request properties in declaration order (pointer parameters are optional).
- Doc comments become method descriptions; lines `@readonly`, `@idempotent`, or `@destructive` set annotations (or attach them programmatically via `WithMethodOptions`).
- Contract warnings (`W001`–`W006`) log at startup and fail startup when `WithStrict(true)`, `ServerOptions.Strict: true`, or `MESHCALL_STRICT=1` is set.

### All four call shapes (reflected vs. programmatic)

You can also construct services dynamically with `NewService(name, opts...)` (`Describe`, `Targeted`, `DefaultBalance`, `SourceModule`, `WithMethodOptions`). Note that `Sticky("session_id")` automatically adds the `"request."` prefix.

| Call shape | Reflected (`ServiceMeta`) signature | Programmatic (`NewService`) helper |
| --- | --- | --- |
| Unary (`unary`) | `(ctx, args...) (Resp, error)` or `Resp` | `HandleUnary[Req, Resp]` |
| Server stream (`server_stream`) | `(ctx, args...) iter.Seq2[Item, error]` | `HandleServerStream[Req, Item]` (`send func(Item) error`) |
| Client stream (`client_stream`) | `(ctx, args..., in iter.Seq2[Item, error]) (Resp, error)` | `HandleClientStream[Req, Item, Resp]` (`*Input[Item]`) |
| Duplex (`duplex`, last resort) | `(ctx, args..., ch *DuplexChannel[In, Out]) error` | `HandleDuplex[Req, In, Out]` (`reason string`, `*Channel[In, Out]`) |

`HandleDuplex` requires a non-empty `reason` explaining why one-way streams or unary calls are insufficient; `*DuplexChannel[In, Out]` is used on reflected methods, while `*Channel[In, Out]` is passed to `HandleDuplex`.

### Dependency injection (`WithDependencies`, `Dependency`, `Meta[T]`)

Any parameter type registered via `WithDependencies(...)` is resolved once per call and stripped from the exported contract:

- `Dependency(fn)` accepts `func([ctx], ...deps)` returning `T`, `(T, error)`, `(T, func(), error)`, or `(T, func() error, error)`. Cleanup functions execute in reverse order when the call ends; circular dependencies fail at registration.
- `Meta[T]("header", opts...)` extracts a request metadata header by distinct Go type (such as `type CallerID string`). Lookup is **case-insensitive for non-reserved headers** (reserved `meshcall-*` keys require exact lowercase). Missing `WithMetaRequired()` headers fail fast with `invalid_argument` before other dependencies run; `WithMetaDefault(v)` supplies a fallback.

### Mounting, serving, draining, and `LocalRouter`

`mesh.Mount(...)` registers `*Service`, `[]*Service`, `ServiceMeta` structs (or pointers), `ServeOption`s, and `MountOption`s. It **returns `*Mesh` for chaining (not `error`)** and **panics** if called on an HTTP(S) `Mesh`, a tunnel `Mesh`, an already-serving `Mesh`, or with an unsupported argument type. Use `ReflectService` / `MustReflectService` to obtain a `*Service` directly for `NewServer` or `WriteContract`.

```go
mesh := meshcall.NewMesh(meshcall.NewRouter("ws://127.0.0.1:8765"))
mesh.Mount(&Workspace{}, meshcall.WithDependencies(dbDep, callerDep))

// Option A: block until SIGINT/SIGTERM, then drain and close
err := mesh.Run(meshcall.WithInstanceID("workspace-1"), meshcall.WithStrict(true))

// Option B: block until ctx is cancelled (or every Router refuses credentials)
err = mesh.Serve(ctx, meshcall.WithInstanceID("workspace-1"))

// Option C: background handle; Close() drains then closes
running, err := mesh.StartServing(ctx, meshcall.WithInstanceID("workspace-1"))
defer running.Close()
_ = mesh.Drain(ctx) // or running.Server.Drain(ctx); RunningServer has no Drain method
```

For tests and self-contained processes, `StartLocalRouter(ctx, opts...)` (or `NewLocalRouter(opts...)` + `Start(ctx)`) manages a local `meshcall-router` subprocess:

```go
router, err := meshcall.StartLocalRouter(ctx, meshcall.WithPort(0))
defer router.Stop()

mesh := meshcall.NewMesh(router)
mesh.Mount(&Workspace{}, meshcall.WithDependencies(dbDep, callerDep))
```

Exact `LocalRouterOption` set: `WithHost`, `WithPort`, `WithUnixSocket`, `WithPipe`, `WithHTTPConfig`, `WithMetricsListen`, `WithAuthFile`, `WithRouterLimits`, and `WithRouterBinary`. (`WithMaxFrameSize` is a `MeshOption`, **not** a `LocalRouterOption`.)
<!-- /mc:block -->

<!-- mc:block id="pkg.go.client-codegen" -->
## Code generation and clients

### Exporting contracts and generating typed clients

Export any Go `*Service` to a portable `.meshcall.json` contract with `WriteContract`, then generate clients for any of the 5 supported targets (`python`, `typescript`, `go`, `swift`, `kotlin`):

```go
if err := meshcall.WriteContract("workspace.meshcall.json", meshcall.MustReflectService(&Workspace{})); err != nil {
	return err
}
```

```bash
meshcall generate workspace.meshcall.json \
  --language go \
  --package-name workspaceclient \
  --output internal/workspaceclient
```

For Go, `meshcall generate` writes a single `client.go` containing all payload structs and a typed client whose method parameters match business arguments 1:1 (injected dependencies and metadata headers are omitted) plus `opts ...meshcall.CallOption`.

### Calling via generated clients

Construct a generated client from `*meshcall.Mesh` or `*meshcall.Client` (both satisfy `meshcall.Caller`). Use `WithOptions` to derive a copy with default call options. Generated clients for `targeted: true` services bind the instance ID at construction:

```go
mesh, err := meshcall.ConnectMesh(ctx,
	meshcall.NewRouter("ws://127.0.0.1:8765"),
	meshcall.WithToken("mk_…"),
)
defer mesh.Close()

workspace := workspaceclient.NewWorkspaceClient(mesh).WithOptions(meshcall.CallOptions{
	Metadata: map[string]string{"x-user-id": "u_42"},
	Timeout:  5 * time.Second,
})
stat, err := workspace.WriteFile(ctx, "/notes.txt", "hello")

// Targeted service client: instance ID bound at construction
actor := actorclient.NewActorClient(mesh, "a")
```

### Raw typed helpers (without codegen)

Call any service directly through a `meshcall.Caller` using `meshcall.Unary`, `ServerStream`, `ClientStream`, and `Duplex` (plus iterator helpers `ServerStreamSeq`, `ClientStreamSeq`, `SliceSeq`, and `SliceItems`). Pass per-call options `WithTimeout`, `WithIdleTimeout`, `WithMetadata`, `WithIdempotencyKey`, `WithInstance`, and `IdempotentCall`. Read streams with `Recv()` (returning `io.EOF` at end) or `for item, err := range stream.All()`.
<!-- /mc:block -->

<!-- mc:block id="pkg.go.transports-failover" -->
## Transports, direct mode, and cluster failover

### Configuring `Router` endpoints

`NewRouter` accepts URL strings, `[]string`, or `RouterOption`s (`WithRouterURLs`, `WithUnixSocket`, `WithPipe`). With no arguments, `NewRouter()` reads `MESHCALL_ROUTER_URL` (comma-separated) or defaults to `ws://127.0.0.1:8765`. Mixing `http(s)://` with `ws(s)://`/`unix://`/`pipe://` panics.

```go
wsRouter := meshcall.NewRouter(meshcall.WithRouterURLs("wss://edge-1.example", "wss://edge-2.example"))
unixRouter := meshcall.NewRouter(meshcall.WithUnixSocket("/tmp/meshcall.sock"))
pipeRouter := meshcall.NewRouter(meshcall.WithPipe("meshcall"))
httpRouter := meshcall.NewRouter("https://router.example")
```

| Transport | Client | Server | Key boundaries |
| --- | --- | --- | --- |
| `ws://` / `wss://` | Full | Full | All 4 call shapes, tunnels, E2E, client interceptors, cluster `Endpoints/list` discovery |
| `http://` / `https://` | Unary, server/client streams, built-in services | **No** (`mesh.Mount` panics) | Auto-selected by `NewMesh` (`net/http`); duplex fails with `method_not_found` (`duplex_over_http`); **HTTP skips client interceptors**; E2E tunnels cannot use HTTP (`NewMesh` panics) |
| `unix://` | Full | Full | Linux, macOS, FreeBSD local transport (`WithUnixSocket`) |
| `pipe://` | Full | Full | Windows local transport (`WithPipe`, `\\.\pipe\<NAME>`) |
| Direct WebSocket | Full | Full | Peer-to-peer without a Router via `WithDirectListen("127.0.0.1:9000")` or `Server.Listen(addr)` |

### Automatic cluster failover (`meshcall.router.v1.Endpoints/list`)

Both `Client` and `Server` poll `meshcall.router.v1.Endpoints/list` in the background (`refresh_after_seconds` clamped to `>= 1s`, default `60s`). On disconnect, reconnect attempts follow this exact candidate priority:

1. Discovered alternate cluster edges (excluding the failed node/URL).
2. Other statically configured Router URLs.
3. The current failed endpoint last.

When connected over `wss://`, discovered `ws://` URLs are discarded so connections never downgrade from TLS. See [Cluster endpoint discovery](../docs/protocol.md#cluster-endpoint-discovery).
<!-- /mc:block -->

<!-- mc:block id="pkg.go.auth-tunnels-e2e" -->
## Authentication, built-in services, tunnels, and E2E encryption

### Static credentials and dynamic `CredentialSource`

Pass at most one credential option to `NewMesh` / `ConnectMesh` (passing more than one panics):

- Static: `WithToken("mk_…")`, `WithAuth(BearerToken("…"))`, `WithAuth(BasicAuth("user", "pass"))`, or `WithTunnel("mtun_…")`. (For hand-built `ClientOptions` / `ServerOptions`, set `Authorization` or `AuthSource`.)
- Dynamic (`type CredentialSource func(ctx context.Context) (string, error)`): `WithTokenSource(fn)` or `WithTunnelSource(fn)`. The runtime invokes the source before every connection, registration, and HTTP request, and asks it again after a Router `401`/`4401` refusal. Returning the wrong credential kind (for example a `mtun_` credential from `WithTokenSource`, or a plain tunnel credential when `WithE2EKey` is pinned) returns `*CredentialSourceError` (never retried); other errors fail the attempt with retryable `unavailable` (`credential_source`).

### Built-in Router clients on `*Mesh`

| Accessor | Service | Methods |
| --- | --- | --- |
| `mesh.Registry()` | `meshcall.router.v1.Registry` | `List(ctx)`, `Describe(ctx, service)`, `DescribeInstance(ctx, instanceID)` |
| `mesh.Auth()` | `meshcall.router.v1.AuthService` | `Whoami(ctx)`, `IssueToken(ctx, req)`, `RenewToken(ctx, tokenID, ttlSeconds)`, `ListTokens(ctx)`, `RevokeToken(ctx, tokenID)` |
| `mesh.Tunnels()` | `meshcall.router.v1.TunnelService` | `Open(ctx, req)` (supports `IntersectScopes`), `Revoke(ctx, tunnelID)`, `List(ctx)`, `ListFiltered(ctx, filter)` |

On the server side, calls authenticated by a temporary token issued with a `principal` carry it in `ctx.TokenPrincipal` (injected by the Router as `meshcall-token-principal`; callers cannot forge it).

### Tunnels and end-to-end encryption (`NK`, `IK`, `IKpsk2`)

A tunnel scopes one caller to one target instance without exposing the rest of the mesh:

- **Instance side**: pass `WithAcceptTunnels(decide)` (`nil` accepts all) and optional `WithTunnelClosed(fn)` in the same `mesh.Mount(...)` call. Handlers read `ctx.Tunnel` (`*Tunnel`, including `ID`, `Principal`, `Scopes`, `Sealed`).
- **E2E key and PSK helpers**: `GenerateE2EKey() (privateKey, publicKey, err)`, `E2EPublicKey(privateKey)`, and `GenerateE2EPSK()`.
- **E2E instance options**: `WithE2EPrivateKey(priv)`, `WithAuthorizeE2EPeer(func(ctx, peer E2EPeer) bool)`, and `WithE2EPairingPSK(func(ctx, pairingID) (psk, ok))` at `StartServing` / `Serve` / `Run`; mount guards `WithRequireE2E()` (refuses plain tunnel offers) and `WithRequireE2EPeer()` (implies `WithRequireE2E`, requires `WithAcceptTunnels`, `WithE2EPrivateKey`, and `WithAuthorizeE2EPeer`; rejects non-authenticated calls before handlers with `permission_denied`, reason `e2e_peer_required`).
- **E2E client options**: `WithTunnel("mtun_e2e.…")` (or `WithTunnelSource`) + `WithE2EKey(pub)` runs `Noise_NK_25519_AESGCM_SHA256` (anonymous client). Adding `WithE2EIdentity(E2EIdentity{PrivateKey, InstanceID, Pairing})` authenticates the client with `Noise_IK_25519_AESGCM_SHA256`, or pairs once via `Noise_IKpsk2_25519_AESGCM_SHA256` when `Pairing: &E2EPairing{ID, PSK}` is set (subsequent reconnects on the same `Mesh` automatically switch to `IK`). Handlers read `ctx.E2E` (`*E2EPeer`: `Protocol`, `Session`, `PeerKey`, `PairingID`, `Tunnel`).
- **Handshake error distinction**: an unknown, spent, or expired pairing returns `unauthenticated` with reason `pairing_unknown`, distinct from cryptographic or authorization failures (`e2e_handshake_failed`).

```go
// Host instance requiring authenticated E2E clients (IK / IKpsk2)
priv, pub, _ := meshcall.GenerateE2EKey()
host := meshcall.NewMesh(router).Mount(
	&Workspace{},
	meshcall.WithAcceptTunnels(nil),
	meshcall.WithTunnelClosed(func(ctx context.Context, ev meshcall.TunnelClosed) {}),
	meshcall.WithRequireE2EPeer(),
)
running, err := host.StartServing(ctx,
	meshcall.WithInstanceID("dev-a"),
	meshcall.WithE2EPrivateKey(priv),
	meshcall.WithAuthorizeE2EPeer(authorizePeer),
	meshcall.WithE2EPairingPSK(lookupPSK),
)
defer running.Close()

// Issuer opens a sealed tunnel pinning the instance's public key
opened, err := issuer.Tunnels().Open(ctx, meshcall.OpenTunnelRequest{
	Instance:  "dev-a",
	Scopes:    []meshcall.TunnelScope{{Service: "workspace.v1"}},
	Principal: "user:alice",
	E2EKey:    pub,
})

// Client pairs once with IKpsk2, then reconnects with IK
clientPriv, _, _ := meshcall.GenerateE2EKey()
clientMesh := meshcall.NewMesh(router,
	meshcall.WithTunnel(opened.Credential),
	meshcall.WithE2EKey(pub),
	meshcall.WithE2EIdentity(meshcall.E2EIdentity{
		PrivateKey: clientPriv,
		InstanceID: "dev-a",
		Pairing:    &meshcall.E2EPairing{ID: pairingID, PSK: psk},
	}),
)
defer clientMesh.Close()
```

See [End-to-end encryption](../docs/protocol.md#end-to-end-encryption).
<!-- /mc:block -->

<!-- mc:block id="pkg.go.errors-policies" -->
## Errors, options, defaults, and caveats

### Error constants and helpers

Return `*meshcall.Error` (with `Code`, `Message`, `Retryable`, `Details`) from a handler to surface a structured error; any other error becomes a sanitized `internal`, and panics are recovered and logged. Inspect errors with `AsError(err)`, `IsCode(err, code)`, `Errorf(code, format, args...)`, and `(*Error).Reason()`. On a server, `Server.Refused()` closes once every Router refuses the instance's credentials (`4401`), and `Server.RefusalError()` returns that `*Error` (surfaced directly by `mesh.Serve` / `mesh.Run`).

| Go constant | Wire code | Typical trigger |
| --- | --- | --- |
| `CodeInvalidArgument` | `invalid_argument` | Schema validation failure, missing `WithMetaRequired()` header, reserved metadata key |
| `CodeMethodNotFound` | `method_not_found` | Unknown service/method, or duplex called over HTTP (`duplex_over_http`) |
| `CodeUnauthenticated` | `unauthenticated` | Invalid/expired/revoked credentials (`token_revoked`, `tunnel_revoked`), `pairing_unknown`, `e2e_handshake_failed` |
| `CodePermissionDenied` | `permission_denied` | ACL refusal, `tunnel_rejected`, `e2e_peer_required`, `policy_violation` |
| `CodeDeadlineExceeded` | `deadline_exceeded` | Call timeout or stream `idle` timeout exceeded |
| `CodeCancelled` | `cancelled` | Caller cancelled `ctx` or sent `call.cancel` |
| `CodeUnavailable` | `unavailable` | Connection lost, `no_instances`, `instance_offline`, `circuit_open`, `router_draining`, `router_shutdown`, `credential_source` |
| `CodeResourceExhausted` | `resource_exhausted` | `overloaded` (`max_inflight` / connection call cap) or `frame_too_large` |
| `CodeProtocolError` | `protocol_error` | Wire framing or `flow_control_violation` |
| `CodeInternal` | `internal` | Unhandled server error, recovered panic, or invalid server output |

### Options and exact defaults

| Option | Default | Notes |
| --- | --- | --- |
| `WithReconnect` (`DefaultReconnect`) | `100ms` → `30s`, `2x`, `±20%` jitter, `MaxAttempts: 0` (infinite) | Exponential backoff on lost connections |
| `WithRetry` (`DefaultRetry`) | `3` attempts, `100ms` → `2s`, `2x`, `±20%` jitter, `[unavailable, resource_exhausted]` | Applies to unary idempotent calls or calls with `WithIdempotencyKey` |
| `WithPing` (`DefaultPingInterval` / `DefaultPingTimeout`) | `15s` interval / `10s` pong timeout | Direct-mode server `DefaultIdleTimeout` is `45s` |
| `WithDeadlineGrace` | `max(1s, 10%)` of call timeout | Wait past `timeout_ms` for peer deadline error before failing locally |
| `WithHandshakeTimeout` | `10s` | Bounds WebSocket upgrade + `hello` / E2E handshake |
| `WithMaxFrameSize` (`DefaultMaxFrameSize`) | `64 MiB` | Max incoming/outgoing logical frame bytes (`MeshOption`, not `LocalRouterOption`) |
| `WithDrainTimeout` | **`10s`** | **Cross-runtime caveat**: Python and TypeScript default to `30s` |
| `WithHeaders`, `WithHTTPTimeout`, `WithHTTPClient` | `nil`, `0`, `http.DefaultClient` | HTTP(S) transport customization |
| `WithPeerID` | Random ID | Client peer ID sent in `hello` |
| `WithInstanceID`, `WithMaxInflight`, `WithAccessLog`, `WithStrict` | Random ID, `0` (unlimited), `false`, `false` | Server configuration options (`ServeOption`) |

### Interceptors, optional-null caveat, and lifecycle

- **Interceptors and observability**: attach `WithClientInterceptors(...)` on `NewMesh` and `WithServerInterceptors(...)` on `Mount`/`Serve`/`StartServing`/`Run` (first interceptor is outermost; `CallInfo` exposes `Service`, `Method`, `Stream`, `Options`, `Trailers`). **HTTP transport skips client interceptors**, and `meshcall-go` ships **no built-in OpenTelemetry package** — propagate `traceparent` via interceptors and configure logging with `WithMeshLogger` / `WithServerLogger`.
- **Optional vs. nullable schema caveat**: Go schema validation **rejects explicit `null`** for non-pointer `omitempty` fields (unlike TypeScript's `normalizeNullOptionals`). Use a pointer field (`*T`) when `null` is valid on the wire; see [Optional vs. nullable fields](../docs/protocol.md#optional-vs-nullable-fields).
- **Lifecycle**: `NewMesh` is lazy (no I/O until the first call or `StartServing`); `ConnectMesh` / `mesh.Connect(ctx)` connects eagerly. `mesh.Close()` drains and closes any active server, closes client connections, and stops any `LocalRouter` auto-started by the `Mesh`.
<!-- /mc:block -->

<!-- mc:block id="pkg.go.verify-links" -->
## Verification and documentation

Format, vet, and run the race-enabled test suite from the monorepo root (set `MESHCALL_ROUTER_BINARY` to include Router-backed integration tests):

```bash
gofmt -l meshcall-go
go -C meshcall-go vet ./...
MESHCALL_ROUTER_BINARY="$PWD/meshcall-router/bin/meshcall-router" go -C meshcall-go test -race ./...
```

- [MeshCall overview](../README.md)
- [Developer guide](../docs/guide.md)
- [Protocol specification](../docs/protocol.md)
- [Router architecture and operations](../docs/router.md)
- [Runtime architecture](../docs/architecture.md)
- [meshcall-router](../meshcall-router/README.md)
<!-- /mc:block -->
