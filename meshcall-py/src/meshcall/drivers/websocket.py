from __future__ import annotations

import asyncio
import time
import uuid
from collections.abc import Sequence
from pathlib import Path
from stat import S_ISSOCK
from typing import TYPE_CHECKING, Any

from websockets.asyncio.client import ClientConnection, connect, unix_connect
from websockets.asyncio.server import Server, ServerConnection, serve, unix_serve
from websockets.exceptions import InvalidStatus

from meshcall.context import (
    DEFAULT_IDLE_TIMEOUT,
    DEFAULT_PING_INTERVAL,
    DEFAULT_PING_TIMEOUT,
    DEFAULT_RECONNECT,
    ReconnectPolicy,
)
from meshcall.credentials import (
    CredentialSource,
    ask_credential_source,
)
from meshcall.driver import ClientDriver, DriverBinding, ServerDriver
from meshcall.drivers.local import (
    check_unix_supported,
    pipe_address,
    pipe_connect,
    pipe_serve,
)
from meshcall.e2e import (
    CONFIRM_TIMEOUT_MS,
    IK,
    IKPSK2,
    NK,
    E2EIdentity,
    Handshake,
    Session,
    b64decode,
    b64encode,
    confirm_ad,
    handshake_failed,
    is_e2e_credential,
    load_private_key,
    load_public_key,
    peer_prologue,
    psk_bytes,
    tunnel_prologue,
)
from meshcall.errors import (
    DeadlineExceededError,
    DriverStateError,
    MeshCallError,
    ProtocolError,
    UnauthenticatedError,
    UnavailableError,
)
from meshcall.protocol import (
    PROTOCOL_VERSION,
    CallErrorFrame,
    CallOpenFrame,
    CallResultFrame,
    HelloAckFrame,
    HelloFrame,
    ServerDrainFrame,
    ServerRegisterAckFrame,
    ServerRegisterFrame,
)
from meshcall.router_auth import RouterCredentials
from meshcall.transport import (
    DEFAULT_MAX_FRAME_SIZE,
    ENDPOINTS_SERVICE,
    FrameConnection,
    PeerClosedError,
    build_failover_uris,
    filter_discovered_endpoints,
    handshake_error,
    is_ws_uri,
)
from meshcall.tunnel import TUNNEL_CAPABILITY, TUNNEL_HOST_SERVICE
from meshcall.worker import cancel_and_wait

if TYPE_CHECKING:
    from meshcall.server import ServerRuntime

MAX_UNIX_SOCKET_PATH_BYTES = 103


def _local_endpoint(
    uri: object, unix_path: str | Path | None, pipe: str | None
) -> tuple[Path | None, str | None]:
    """Validate the choice of exactly one endpoint; return (unix path, pipe address)."""
    if sum(value is not None for value in (uri, unix_path, pipe)) != 1:
        raise ValueError("Set exactly one of uri, unix_path or pipe")
    if unix_path is not None:
        check_unix_supported()
    return (
        Path(unix_path) if unix_path is not None else None,
        pipe_address(pipe) if pipe is not None else None,
    )


class WebSocketClientDriver(ClientDriver):
    """Connect to a direct server or a Router.

    ``uri`` may be a list: endpoints are tried in order starting from the last
    one that worked, so several independent Routers give failover without any
    Router-side coordination.
    """

    def __init__(
        self,
        uri: str | Sequence[str] | None = None,
        *,
        unix_path: str | Path | None = None,
        pipe: str | None = None,
        peer_id: str | None = None,
        max_frame_size: int = DEFAULT_MAX_FRAME_SIZE,
        auth: RouterCredentials | None = None,
        ping_interval: float | None = DEFAULT_PING_INTERVAL,
        ping_timeout: float = DEFAULT_PING_TIMEOUT,
        e2e_key: str | None = None,
        e2e_identity: E2EIdentity | None = None,
        auth_source: CredentialSource | None = None,
    ) -> None:
        #: Pinned instance public key: handshake on every connection and seal.
        self.e2e_key = e2e_key
        #: This client's own key: it authenticates itself (IK / IKpsk2).
        self.e2e_identity = e2e_identity
        # Set once the instance confirmed the pairing: later handshakes use IK.
        self._paired = False
        if e2e_identity is not None and e2e_key is None:
            raise ValueError("e2e_identity needs the instance's e2e_key")
        #: Asked for a bearer credential before every connection instead of
        #: ``auth`` (docs/protocol.md → Credential sources).
        self.auth_source = auth_source
        if auth_source is None:
            _check_e2e_agreement(auth.token if auth is not None else None, e2e_key)
        self.unix_path, self.pipe = _local_endpoint(uri, unix_path, pipe)
        self.uris: tuple[str, ...] = (
            () if uri is None else ((uri,) if isinstance(uri, str) else tuple(uri))
        )
        if uri is not None and not self.uris:
            raise ValueError("uri list must not be empty")
        self.uri = self.uris[0] if self.uris else None
        self._cursor = 0
        self._active_uri: str | None = None
        self._discovered_other: tuple[str, ...] = ()
        self.peer_id = peer_id or uuid.uuid4().hex
        self.max_frame_size = max_frame_size
        self.auth = auth
        self.ping_interval = ping_interval
        self.ping_timeout = ping_timeout
        self._connection: FrameConnection | None = None

    @property
    def endpoint(self) -> str | None:
        """The URI of the current (or most recently used) connection."""
        if self._active_uri is not None:
            return self._active_uri
        return self.uris[self._cursor % len(self.uris)] if self.uris else None

    def update_discovered_endpoints(
        self, active_uri: str, other_uris: tuple[str, ...]
    ) -> None:
        if self._active_uri == active_uri:
            self._discovered_other = other_uris

    async def connect(self) -> FrameConnection:
        if self._connection is not None:
            return self._connection
        if not self.uris:  # a Unix socket or a named pipe
            self._connection = await self._connect_one(None)
            return self._connection
        if self._discovered_other:
            candidates = build_failover_uris(
                self._discovered_other, self.uris, self._cursor, self._active_uri
            )
        else:
            candidates = [
                self.uris[(self._cursor + offset) % len(self.uris)]
                for offset in range(len(self.uris))
            ]
        last: BaseException | None = None
        for uri in candidates:
            try:
                connection = await self._connect_one(uri)
            except (OSError, ConnectionError, MeshCallError) as exc:
                last = exc
                continue
            self._active_uri = uri
            if uri in self.uris:
                self._cursor = self.uris.index(uri)
            self._connection = connection
            return connection
        assert last is not None
        raise last

    async def _current_auth(self) -> RouterCredentials | None:
        if self.auth_source is None:
            return self.auth
        e2e_key = self.e2e_key
        token = await ask_credential_source(
            self.auth_source, lambda value: _check_e2e_agreement(value, e2e_key)
        )
        # The handshake binds the session to the credential it connects with.
        self.auth = RouterCredentials.bearer(token)
        return self.auth

    async def _connect_one(self, uri: str | None) -> FrameConnection:
        websocket = await _connect_endpoint(
            uri=uri,
            unix_path=self.unix_path,
            pipe=self.pipe,
            max_frame_size=self.max_frame_size,
            auth=await self._current_auth(),
        )
        connection = FrameConnection(
            websocket,
            max_frame_size=self.max_frame_size,
            source="client",
            ping_interval=self.ping_interval,
            ping_timeout=self.ping_timeout,
        )
        try:
            await connection.send(HelloFrame(role="client", peer_id=self.peer_id))
            response = await connection.receive()
            if not isinstance(response, HelloAckFrame):
                raise ProtocolError("Expected hello.ack from WebSocket endpoint")
            if response.protocol != PROTOCOL_VERSION:
                raise ProtocolError(f"Unsupported protocol: {response.protocol}")
            if self.e2e_key is not None:
                try:
                    connection.e2e = await self._e2e_handshake(connection)
                except PeerClosedError as exc:
                    err = exc.error
                    if err.reason not in ("e2e_handshake_failed", "pairing_unknown"):
                        err = MeshCallError.from_code(
                            err.code,
                            err.message,
                            retryable=err.retryable,
                            details={**(err.details or {}), "stage": "e2e_handshake"},
                        )
                    raise err from exc
                except MeshCallError as exc:
                    details = exc.details or {}
                    if (
                        exc.reason not in ("e2e_handshake_failed", "pairing_unknown")
                        and "stage" not in details
                    ):
                        raise MeshCallError.from_code(
                            exc.code,
                            exc.message,
                            retryable=exc.retryable,
                            details={**details, "stage": "e2e_handshake"},
                        ) from exc
                    raise
                except (OSError, ConnectionError) as exc:
                    raise UnavailableError(
                        f"End-to-end handshake interrupted: {exc}",
                        retryable=True,
                        details={"source": "client", "stage": "e2e_handshake"},
                    ) from exc
        except PeerClosedError as exc:
            await connection.close()
            raise exc.error from exc
        except BaseException:
            await connection.close()
            raise
        return connection

    async def _e2e_handshake(self, connection: FrameConnection) -> Session:
        """Noise with the pinned instance key, bound to this tunnel's
        credential, before any call; never falls back to plain calls or to a
        weaker handshake (docs/protocol.md → End-to-end encryption)."""
        assert self.e2e_key is not None
        assert self.auth is not None and self.auth.token is not None
        identity = self.e2e_identity
        pairing = (
            identity.pairing if identity is not None and not self._paired else None
        )
        if identity is None:
            protocol, prologue = NK, tunnel_prologue(self.auth.token)
        else:
            protocol = IKPSK2 if pairing is not None else IK
            prologue = peer_prologue(self.auth.token, identity.instance_id)
        handshake = Handshake(
            protocol,
            initiator=True,
            prologue=prologue,
            s=load_private_key(identity.private_key) if identity is not None else None,
            rs=load_public_key(self.e2e_key),
            psk=psk_bytes(pairing.psk) if pairing is not None else None,
        )
        request: dict[str, Any] = {"message": b64encode(handshake.write_message())}
        if protocol != NK:
            request["protocol"] = protocol
        if pairing is not None:
            request["pairing_id"] = pairing.id
        answer = await _tunnel_host_call(connection, request, 10_000)
        try:
            handshake.read_message(b64decode(str(answer.get("message", ""))))
        except Exception as exc:
            raise handshake_failed(
                "message 2 is not from the pinned instance key", "client"
            ) from exc
        session = handshake.split()
        if pairing is not None:
            # Prove the PSK; the instance accepts this client only then.
            confirm = session.seal(b"{}", confirm_ad(session.id))
            await _tunnel_host_call(
                connection,
                {"session": session.id, "confirm": confirm},
                CONFIRM_TIMEOUT_MS,
            )
            self._paired = True
        return session

    async def close(self) -> None:
        if self._connection is not None:
            connection, self._connection = self._connection, None
            await connection.close()
            # The next connect() starts from the following endpoint: a
            # connection that just died is the least likely to come back first.
            if len(self.uris) > 1:
                self._cursor = (self._cursor + 1) % len(self.uris)


class WebSocketDirectServerDriver(ServerDriver):
    def __init__(
        self,
        host: str | None = None,
        port: int | None = None,
        *,
        unix_path: str | Path | None = None,
        pipe: str | None = None,
        max_frame_size: int = DEFAULT_MAX_FRAME_SIZE,
        idle_timeout: float | None = DEFAULT_IDLE_TIMEOUT,
        instance_id: str | None = None,
    ) -> None:
        super().__init__(instance_id=instance_id)
        if (unix_path is not None or pipe is not None) and (
            host is not None or port is not None
        ):
            raise ValueError(
                "A Unix socket or named pipe cannot be combined with host or port"
            )
        self.host = host or "127.0.0.1"
        self.port = 0 if port is None else port
        if unix_path is not None or pipe is not None:
            self.unix_path, self.pipe = _local_endpoint(None, unix_path, pipe)
        else:
            self.unix_path, self.pipe = None, None
        self.max_frame_size = max_frame_size
        self.idle_timeout = idle_timeout
        self._server: Server | None = None
        self._connections: set[FrameConnection] = set()

    @property
    def bound_port(self) -> int:
        if self.unix_path is not None or self.pipe is not None:
            raise DriverStateError("A local listener does not have a TCP port")
        if self._server is None or not self._server.sockets:
            raise DriverStateError("WebSocket server is not running")
        return int(self._server.sockets[0].getsockname()[1])

    async def start(
        self,
        binding: DriverBinding,
        runtime: ServerRuntime,
    ) -> None:
        self.check_binding(binding)

        async def handler(websocket: ServerConnection) -> None:
            connection = FrameConnection(
                websocket,
                max_frame_size=self.max_frame_size,
                source="server",
                idle_timeout=self.idle_timeout,
            )
            self._connections.add(connection)
            try:
                hello = await connection.receive()
                if not isinstance(hello, HelloFrame) or hello.role != "client":
                    raise ProtocolError("Direct server expects a client hello")
                if hello.protocol != PROTOCOL_VERSION:
                    raise ProtocolError(f"Unsupported protocol: {hello.protocol}")
                await connection.send(HelloAckFrame(connection_id=uuid.uuid4().hex))
                await runtime.serve_connection(connection)
            finally:
                self._connections.discard(connection)
                await connection.close()

        if self.pipe is not None:
            self._server = await pipe_serve(
                handler, self.pipe, max_size=self.max_frame_size
            )
        elif self.unix_path is not None:
            if len(str(self.unix_path).encode()) > MAX_UNIX_SOCKET_PATH_BYTES:
                raise DriverStateError(
                    "Unix socket path exceeds the portable 103-byte limit"
                )
            if self.unix_path.exists():
                raise DriverStateError(
                    f"Unix socket path already exists: {self.unix_path}"
                )
            self.unix_path.parent.mkdir(parents=True, exist_ok=True)
            self._server = await unix_serve(
                handler,
                str(self.unix_path),
                max_size=self.max_frame_size,
            )
        else:
            self._server = await serve(
                handler,
                self.host,
                self.port,
                max_size=self.max_frame_size,
            )

    async def drain(
        self,
        binding: DriverBinding,
        runtime: ServerRuntime,
        *,
        timeout: float,
    ) -> None:
        self.check_binding(binding)
        if self._server is not None:
            # Stop accepting; existing connections keep running their calls.
            self._server.close(close_connections=False)
        await runtime.wait_idle(timeout)

    async def stop(self, binding: DriverBinding) -> None:
        self.check_binding(binding)
        server, self._server = self._server, None
        if server is not None:
            server.close(close_connections=False)
        # Close our connections ourselves (a drain may have already closed the
        # listener, in which case wait_closed would block on them forever).
        connections = tuple(self._connections)
        self._connections.clear()
        for connection in connections:
            await connection.close()
        if server is not None:
            await server.wait_closed()
        if (
            self.unix_path is not None
            and self.unix_path.exists()
            and S_ISSOCK(self.unix_path.stat().st_mode)
        ):
            self.unix_path.unlink()


class WebSocketRouterServerDriver(ServerDriver):
    """Register a service instance with one or more Routers.

    With several URIs the instance keeps one registration per Router, each
    with its own reconnect loop, so clients can fail over between Routers
    without any Router-side coordination. ``start()`` succeeds as soon as one
    Router accepted the registration; the others keep retrying.
    """

    def __init__(
        self,
        uri: str | Sequence[str] | None = None,
        *,
        unix_path: str | Path | None = None,
        pipe: str | None = None,
        instance_id: str | None = None,
        max_frame_size: int = DEFAULT_MAX_FRAME_SIZE,
        auth: RouterCredentials | None = None,
        ping_interval: float | None = DEFAULT_PING_INTERVAL,
        ping_timeout: float = DEFAULT_PING_TIMEOUT,
        reconnect: ReconnectPolicy = DEFAULT_RECONNECT,
        auth_source: CredentialSource | None = None,
    ) -> None:
        super().__init__(instance_id=instance_id)
        #: Asked for a bearer credential before every registration attempt;
        #: a Router refusing it is retried, asking again, instead of given up.
        self.auth_source = auth_source
        self.unix_path, self.pipe = _local_endpoint(uri, unix_path, pipe)
        uris = () if uri is None else ((uri,) if isinstance(uri, str) else tuple(uri))
        if uri is not None and not uris:
            raise ValueError("uri list must not be empty")
        self.uri = uris[0] if uris else None
        self.max_frame_size = max_frame_size
        self.auth = auth
        self.ping_interval = ping_interval
        self.ping_timeout = ping_timeout
        self.reconnect = reconnect
        endpoints: list[str | None] = list(uris) if uris else [None]
        self._links = [_RouterLink(self, endpoint) for endpoint in endpoints]
        self._draining = False
        self._refused: asyncio.Future[UnauthenticatedError] | None = None

    @property
    def connected(self) -> bool:
        """Whether at least one Router currently holds this instance's registration."""
        return any(link.connection is not None for link in self._links)

    @property
    def connected_endpoints(self) -> tuple[str | None, ...]:
        return tuple(
            link.endpoint for link in self._links if link.connection is not None
        )

    async def start(
        self,
        binding: DriverBinding,
        runtime: ServerRuntime,
    ) -> None:
        self.check_binding(binding)
        self._refused = asyncio.get_running_loop().create_future()
        results = await asyncio.gather(
            *(link.register(runtime) for link in self._links), return_exceptions=True
        )
        failures = [r for r in results if isinstance(r, BaseException)]
        if len(failures) == len(self._links):
            raise failures[0]
        for link, result in zip(self._links, results, strict=True):
            if isinstance(result, UnauthenticatedError) and self.auth_source is None:
                link.refuse(runtime, result)
                continue
            if isinstance(result, BaseException):
                runtime.logger.warning(  # noqa: PLE1205
                    "Router {} rejected or refused instance {} at start ({}); retrying in the background",
                    link.endpoint,
                    self.instance_id,
                    result,
                )
            link.task = asyncio.create_task(
                link.supervise(
                    runtime, initial_failure=isinstance(result, BaseException)
                ),
                name=f"meshcall-router-server-{self.instance_id}",
            )

    async def wait_refused(self) -> UnauthenticatedError:
        """Resolves once every Router refused this instance's credentials."""
        if self._refused is None:
            await asyncio.get_running_loop().create_future()
        assert self._refused is not None
        return await asyncio.shield(self._refused)

    def _link_refused(self, error: UnauthenticatedError) -> None:
        if (
            self._refused is not None
            and not self._refused.done()
            and all(link.refused for link in self._links)
        ):
            self._refused.set_result(error)

    async def drain(
        self,
        binding: DriverBinding,
        runtime: ServerRuntime,
        *,
        timeout: float,
    ) -> None:
        self.check_binding(binding)
        self._draining = True
        started = time.monotonic()
        acks = [
            link.send_drain() for link in self._links if link.connection is not None
        ]
        if acks:
            async with asyncio.timeout(timeout):
                await asyncio.gather(*acks, return_exceptions=True)
        remaining = max(0.0, timeout - (time.monotonic() - started))
        await runtime.wait_idle(remaining)

    async def stop(self, binding: DriverBinding) -> None:
        self.check_binding(binding)
        await asyncio.gather(*(link.close() for link in self._links))


class _RouterLink:
    """One registration with one Router, supervised independently."""

    def __init__(
        self, driver: WebSocketRouterServerDriver, endpoint: str | None
    ) -> None:
        self.driver = driver
        self.configured_endpoint = endpoint
        self.endpoint = endpoint
        self.connection: FrameConnection | None = None
        self.task: asyncio.Task[None] | None = None
        self._endpoints_task: asyncio.Task[None] | None = None
        self._discovered_other: tuple[str, ...] = ()
        self.refused = False

    async def register(self, runtime: ServerRuntime) -> None:
        self.connection = await self._open(runtime, self.endpoint)

    def refuse(self, runtime: ServerRuntime, error: UnauthenticatedError) -> None:
        """The same credentials fail the same way again: stop reconnecting."""
        runtime.logger.error(  # noqa: PLE1205
            "Router {} refused the credentials of instance {}; not retrying: {}",
            self.endpoint or self.driver.unix_path or self.driver.pipe,
            self.driver.instance_id,
            error,
        )
        self.refused = True
        self.driver._link_refused(error)

    async def _open(
        self, runtime: ServerRuntime, uri: str | None = None
    ) -> FrameConnection:
        driver = self.driver
        auth = driver.auth
        if driver.auth_source is not None:
            auth = RouterCredentials.bearer(
                await ask_credential_source(driver.auth_source)
            )
        target_uri = uri if uri is not None else self.endpoint
        websocket = await _connect_endpoint(
            uri=target_uri,
            unix_path=driver.unix_path,
            pipe=driver.pipe,
            max_frame_size=driver.max_frame_size,
            auth=auth,
        )
        connection = FrameConnection(
            websocket,
            max_frame_size=driver.max_frame_size,
            source="server",
            ping_interval=driver.ping_interval,
            ping_timeout=driver.ping_timeout,
        )
        try:
            await connection.send(
                HelloFrame(
                    role="server",
                    peer_id=driver.instance_id,
                    instance_id=driver.instance_id,
                    capabilities=(
                        [TUNNEL_CAPABILITY] if runtime.tunnels.enabled else None
                    ),
                )
            )
            hello_ack = await connection.receive()
            if not isinstance(hello_ack, HelloAckFrame):
                raise ProtocolError("Expected hello.ack from WebSocket Router")
            if hello_ack.protocol != PROTOCOL_VERSION:
                raise ProtocolError(f"Unsupported protocol: {hello_ack.protocol}")
            await connection.send(
                ServerRegisterFrame(
                    instance_id=driver.instance_id,
                    services=runtime.registration(),
                    max_inflight=runtime.max_inflight,
                )
            )
            register_ack = await connection.receive()
            if (
                not isinstance(register_ack, ServerRegisterAckFrame)
                or register_ack.instance_id != driver.instance_id
            ):
                raise ProtocolError("Expected matching server.register.ack")
        except PeerClosedError as exc:
            # The Router said why it refused (a 1008 with the reason, a 4401).
            await connection.close()
            raise exc.error from exc
        except BaseException:
            await connection.close()
            raise
        return connection

    async def send_drain(self) -> None:
        connection = self.connection
        if connection is None:
            return
        ack = connection.drain_ack()
        await connection.send(ServerDrainFrame())
        await ack

    async def supervise(self, runtime: ServerRuntime, *, initial_failure: bool) -> None:
        """Serve this Router's connection and re-register after it drops."""
        driver = self.driver
        where = (
            f"instance {driver.instance_id} at "
            f"{self.endpoint or driver.unix_path or driver.pipe}"
        )
        while True:
            if self.connection is None:
                if driver._draining or not driver.reconnect.enabled:
                    if not initial_failure:
                        runtime.logger.warning(  # noqa: PLE1205
                            "Router connection lost for {}; reconnect disabled", where
                        )
                    return
                if not initial_failure:
                    runtime.logger.warning(  # noqa: PLE1205
                        "Router connection lost for {}; reconnecting", where
                    )
                initial_failure = False
                for delay in driver.reconnect.delays():
                    await asyncio.sleep(delay)
                    configured = (
                        (self.configured_endpoint,)
                        if self.configured_endpoint is not None
                        else ()
                    )
                    candidates: list[str | None]
                    if self._discovered_other and configured:
                        candidates = list(
                            build_failover_uris(
                                self._discovered_other,
                                configured,
                                0,
                                self.endpoint,
                            )
                        )
                    else:
                        candidates = [self.endpoint]
                    last_exc: Exception | None = None
                    for candidate in candidates:
                        try:
                            self.connection = await self._open(runtime, candidate)
                        except UnauthenticatedError as exc:
                            if driver.auth_source is None:
                                self.refuse(runtime, exc)
                                return
                            runtime.logger.warning(  # noqa: PLE1205
                                "Router refused the credential of {}; asking the source again: {}",
                                where,
                                exc,
                            )
                            last_exc = exc
                            break
                        except (OSError, ConnectionError, MeshCallError) as exc:
                            last_exc = exc
                            continue
                        self.endpoint = candidate
                        runtime.logger.info(  # noqa: PLE1205
                            "Router connection restored for instance {} at {}",
                            driver.instance_id,
                            candidate,
                        )
                        break
                    if self.connection is not None:
                        break
                    if last_exc is not None and not isinstance(
                        last_exc, UnauthenticatedError
                    ):
                        runtime.logger.warning(  # noqa: PLE1205
                            "Router re-registration failed for {}: {}", where, last_exc
                        )
                    runtime.logger.warning(  # noqa: PLE1205
                        "Router re-registration failed for {}: {}", where, last_exc
                    )
                else:
                    runtime.logger.error(  # noqa: PLE1205
                        "Giving up on Router reconnection for {}", where
                    )
                    return
            connection = self.connection
            assert connection is not None
            endpoints_task: asyncio.Task[None] | None = None
            if is_ws_uri(self.endpoint):
                assert self.endpoint is not None
                endpoints_task = asyncio.create_task(
                    self._refresh_endpoints_loop(connection, self.endpoint),
                    name=f"meshcall-server-endpoints-{driver.instance_id}",
                )
                self._endpoints_task = endpoints_task
            try:
                await runtime.serve_connection(connection, from_router=True)
            finally:
                if self._endpoints_task is endpoints_task:
                    self._endpoints_task = None
                if endpoints_task is not None and not endpoints_task.done():
                    await cancel_and_wait(endpoints_task)
            if self.connection is not connection:
                return  # stop() took the connection away
            self.connection = None
            refusal = connection.refusal
            await connection.close()  # releases the sender task of the dead socket
            if isinstance(refusal, UnauthenticatedError):
                if driver.auth_source is None:
                    self.refuse(runtime, refusal)  # the Router closed it with 4401
                    return
                # A source may have a new credential: reconnect, asking it.
                runtime.logger.warning(  # noqa: PLE1205
                    "Router refused the credential of {}; asking the source again: {}",
                    where,
                    refusal,
                )

    async def _refresh_endpoints_loop(
        self, connection: FrameConnection, active_uri: str
    ) -> None:
        while self.connection is connection:
            try:
                response = await connection.call_router(ENDPOINTS_SERVICE, "list", {})
            except (OSError, ConnectionError, MeshCallError, TimeoutError):
                return
            if isinstance(response, CallErrorFrame):
                if response.error.code == "method_not_found":
                    return
                await asyncio.sleep(5.0)
                continue
            assert isinstance(response, CallResultFrame)
            filtered = filter_discovered_endpoints(active_uri, response.payload)
            if filtered is None:
                refresh_after = 60.0
            else:
                others, refresh_after = filtered
                if self.connection is connection and self.endpoint == active_uri:
                    self._discovered_other = others
            await asyncio.sleep(refresh_after)

    async def close(self) -> None:
        endpoints_task, self._endpoints_task = self._endpoints_task, None
        connection, self.connection = self.connection, None
        task, self.task = self.task, None
        if endpoints_task is not None:
            await cancel_and_wait(endpoints_task)
        if connection is not None:
            await connection.close()
        if task is not None:
            await cancel_and_wait(task)


async def _tunnel_host_call(
    connection: FrameConnection, payload: dict[str, Any], timeout_ms: int
) -> dict[str, Any]:
    """One TunnelHost/handshake call before any other call on the connection."""
    call_id = uuid.uuid4().hex

    async def _exchange() -> dict[str, Any]:
        await connection.send(
            CallOpenFrame(
                call_id=call_id,
                service=TUNNEL_HOST_SERVICE,
                method="handshake",
                payload=payload,
                timeout_ms=timeout_ms,
            )
        )
        while True:
            frame = await connection.receive()
            if getattr(frame, "call_id", None) != call_id:
                continue
            if isinstance(frame, CallErrorFrame):
                details = frame.error.details or {}
                if details.get("reason") in ("e2e_handshake_failed", "pairing_unknown"):
                    # The instance's own answer: it refused the handshake.
                    raise UnauthenticatedError(frame.error.message, details=details)
                raise MeshCallError.from_code(
                    frame.error.code,
                    frame.error.message,
                    retryable=frame.error.retryable,
                    details={**details, "stage": "e2e_handshake"},
                )
            if isinstance(frame, CallResultFrame):
                return frame.payload if isinstance(frame.payload, dict) else {}

    try:
        return await asyncio.wait_for(_exchange(), timeout=timeout_ms / 1000.0)
    except TimeoutError as exc:
        raise DeadlineExceededError(
            "End-to-end handshake timed out",
            details={"source": "client", "stage": "e2e_handshake"},
        ) from exc


async def _connect_endpoint(**options: Any) -> ClientConnection:
    """Open the WebSocket; an HTTP refusal of the upgrade becomes its error."""
    try:
        return await _open_endpoint(**options)
    except InvalidStatus as exc:
        response = exc.response
        body = response.body.decode(errors="replace") if response.body else ""
        error = handshake_error(response.status_code, body)
        if error is None:
            raise
        raise error from exc


async def _open_endpoint(
    *,
    uri: str | None,
    unix_path: Path | None,
    pipe: str | None = None,
    max_frame_size: int,
    auth: RouterCredentials | None = None,
) -> ClientConnection:
    headers = (
        {"Authorization": auth.authorization_header()} if auth is not None else None
    )
    if pipe is not None:
        return await pipe_connect(
            pipe, max_size=max_frame_size, additional_headers=headers
        )
    if unix_path is not None:
        return await unix_connect(
            str(unix_path),
            uri="ws://localhost/",
            max_size=max_frame_size,
            additional_headers=headers,
        )
    if uri is None:
        raise DriverStateError("WebSocket URI is not configured")
    if uri.startswith("pipe://"):
        return await pipe_connect(
            pipe_address(uri.removeprefix("pipe://")),
            max_size=max_frame_size,
            additional_headers=headers,
        )
    if uri.startswith("unix://"):
        check_unix_supported()
        return await unix_connect(
            uri.removeprefix("unix://"),
            uri="ws://localhost/",
            max_size=max_frame_size,
            additional_headers=headers,
        )
    return await connect(uri, max_size=max_frame_size, additional_headers=headers)


def _check_e2e_agreement(bearer: str | None, e2e_key: str | None) -> None:
    if bearer is not None and is_e2e_credential(bearer) and e2e_key is None:
        raise ValueError(
            "This is an end-to-end tunnel credential: pass the instance's "
            "e2e_key the issuer gave you"
        )
    if e2e_key is not None and (bearer is None or not is_e2e_credential(bearer)):
        raise ValueError(
            "e2e_key needs the credential of an end-to-end tunnel (mtun_e2e.…)"
        )
