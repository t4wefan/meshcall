from __future__ import annotations

import asyncio
import contextlib
import uuid
from collections import deque
from collections.abc import Sequence
from dataclasses import dataclass
from typing import TYPE_CHECKING, Any, Literal, Protocol

from websockets.exceptions import ConnectionClosed

from meshcall.errors import (
    MeshCallError,
    PermissionDeniedError,
    ResourceExhaustedError,
    UnauthenticatedError,
    UnavailableError,
)
from meshcall.protocol import (
    CallCancelFrame,
    CallErrorFrame,
    CallOpenFrame,
    CallResultFrame,
    Frame,
    PingFrame,
    PongFrame,
    ServerDrainAckFrame,
    StreamWindowFrame,
    decode_frame,
    encode_frame,
)
from meshcall.worker import cancel_and_wait

if TYPE_CHECKING:
    from meshcall.e2e import Session

#: Largest encoded frame, sent or received, unless configured smaller; also
#: the Router's ceiling.
DEFAULT_MAX_FRAME_SIZE = 64 * 1024 * 1024
ENDPOINTS_SERVICE = "meshcall.router.v1.Endpoints"


def is_ws_uri(uri: str | None) -> bool:
    if uri is None:
        return False
    return uri.lower().startswith(("ws://", "wss://"))


def filter_discovered_endpoints(
    active_uri: str, payload: Any
) -> tuple[tuple[str, ...], float] | None:
    """Filter Endpoints/list response to usable alternate ws(s) URLs.

    Never downgrades ``wss://`` to ``ws://``, ignores non-WebSocket endpoints,
    and excludes the currently answering node and ``active_uri``.
    """
    if not isinstance(payload, dict):
        return None
    raw_endpoints = payload.get("endpoints")
    if not isinstance(raw_endpoints, list):
        return None
    require_tls = active_uri.lower().startswith("wss://")
    answering_node = ""
    if raw_endpoints and isinstance(raw_endpoints[0], dict):
        node_val = raw_endpoints[0].get("node")
        if isinstance(node_val, str):
            answering_node = node_val
    seen: set[str] = {active_uri}
    others: list[str] = []
    for entry in raw_endpoints:
        if not isinstance(entry, dict):
            continue
        node = entry.get("node")
        if isinstance(node, str) and node and answering_node and node == answering_node:
            continue
        url = entry.get("url")
        if not isinstance(url, str) or url in seen or not is_ws_uri(url):
            continue
        if require_tls and url.lower().startswith("ws://"):
            continue
        seen.add(url)
        others.append(url)
    raw_refresh = payload.get("refresh_after_seconds", 60)
    if isinstance(raw_refresh, (int, float)) and raw_refresh > 0:
        refresh_after = max(1.0, float(raw_refresh))
    else:
        refresh_after = 60.0
    return tuple(others), refresh_after


def build_failover_uris(
    discovered: Sequence[str],
    configured: Sequence[str],
    cursor: int,
    active_uri: str | None,
) -> list[str]:
    seen: set[str] = set()
    out: list[str] = []
    for uri in discovered:
        if uri not in seen:
            seen.add(uri)
            out.append(uri)
    active_fallback: str | None = None
    if configured:
        for offset in range(len(configured)):
            uri = configured[(cursor + offset) % len(configured)]
            if active_uri is not None and uri == active_uri:
                active_fallback = uri
                continue
            if uri not in seen:
                seen.add(uri)
                out.append(uri)
    if active_fallback is not None and active_fallback not in seen:
        out.append(active_fallback)
    return out


def is_frame_too_large(error: BaseException) -> bool:
    """Whether ``error`` is a frame that ``FrameConnection.send`` did not send."""
    return (
        isinstance(error, ResourceExhaustedError)
        and (error.details or {}).get("reason") == "frame_too_large"
    )


#: WebSocket close status for credentials that are not (or no longer) valid.
CLOSE_UNAUTHENTICATED = 4401
#: Close reasons that name an error reason (docs/protocol.md → Tunnels).
_CLOSE_REASONS = frozenset(
    {"tunnel_revoked", "tunnel_closed", "key_changed", "token_revoked"}
)


class PeerClosedError(ConnectionError):
    """The peer closed the connection with a status that says why.

    ``error`` is the MeshCall error calls on the connection fail with.
    """

    def __init__(self, error: MeshCallError) -> None:
        super().__init__(error.message)
        self.error = error


def close_error(code: int | None, reason: str) -> MeshCallError | None:
    """The error a Router close status stands for, or ``None`` for a plain loss.

    4401: the credentials are not, or are no longer, valid (a revoked
    tunnel says ``tunnel_revoked``, a revoked token ``token_revoked``); 1008: the Router refused the
    connection's request (a registration, a role) and says why.
    """
    if code == CLOSE_UNAUTHENTICATED:
        details: dict[str, object] = {"source": "router"}
        if reason in _CLOSE_REASONS:
            details["reason"] = reason
        return UnauthenticatedError(
            f"The Router closed the connection: {reason or 'unauthenticated'}",
            details=details,
        )
    if code == 1008:
        return PermissionDeniedError(
            f"The Router refused the connection: {reason or 'policy violation'}",
            details={"source": "router", "reason": "policy_violation"},
        )
    # Credentials in hello refused like their header counterparts: 4000 + the
    # HTTP status (403, 429, 503). The last two are temporary.
    if code in (4403, 4429, 4503):
        return handshake_error(code - 4000, reason)
    return None


def handshake_error(status: int, body: str = "") -> MeshCallError | None:
    """The error an HTTP status refusing a WebSocket upgrade stands for."""
    text = f" (HTTP {status})" + (f": {body.strip()}" if body.strip() else "")
    if status == 401:
        return UnauthenticatedError(
            f"The Router refused the credentials{text}", details={"source": "router"}
        )
    if status == 403:
        return PermissionDeniedError(
            f"The Router refused the connection{text}", details={"source": "router"}
        )
    if status == 429:
        return ResourceExhaustedError(
            f"The Router refused the connection{text}",
            retryable=True,
            details={"source": "router"},
        )
    if status == 503:
        return UnavailableError(
            f"The Router is busy{text}", retryable=True, details={"source": "router"}
        )
    return None


def _closed_by(exc: ConnectionClosed) -> ConnectionError:
    received = exc.rcvd
    error = close_error(received.code, received.reason) if received else None
    if error is not None:
        return PeerClosedError(error)
    return ConnectionError("WebSocket connection is closed")


def connection_lost(error: BaseException) -> MeshCallError:
    """The error calls fail with when their connection goes away."""
    if isinstance(error, PeerClosedError):
        return error.error
    return UnavailableError("Connection was lost", retryable=True)


class WebSocketLike(Protocol):
    async def send(self, message: str | bytes) -> None: ...

    async def recv(self, decode: bool | None = None) -> str | bytes: ...

    async def close(self, code: int = 1000, reason: str = "") -> None: ...


class FrameConnection:
    """Frame ordering, fairness, and liveness over one WebSocket.

    Protocol ``ping``/``pong`` frames are handled here so that neither the
    client nor the server runtime sees them. A connecting peer passes
    ``ping_interval``/``ping_timeout`` and this connection keeps itself alive;
    an accepting peer passes ``idle_timeout`` and this connection drops a peer
    that stays silent for that long.
    """

    def __init__(
        self,
        websocket: WebSocketLike,
        *,
        max_frame_size: int,
        source: Literal["client", "server"],
        ping_interval: float | None = None,
        ping_timeout: float | None = None,
        idle_timeout: float | None = None,
    ) -> None:
        self._websocket = websocket
        self._max_frame_size = max_frame_size
        #: The connection's end-to-end session, set by the client's handshake.
        self.e2e: Session | None = None
        self._source = source
        self._ping_interval = ping_interval
        self._ping_timeout = ping_timeout
        self._idle_timeout = idle_timeout
        self._control_queue: deque[_PendingFrame] = deque()
        self._call_queues: dict[str, deque[_PendingFrame]] = {}
        self._call_order: deque[str] = deque()
        self._send_ready = asyncio.Event()
        self._sender_task: asyncio.Task[None] | None = None
        self._keepalive_task: asyncio.Task[None] | None = None
        self._pending_pong: asyncio.Future[None] | None = None
        self._pending_nonce: str | None = None
        self._drain_ack: asyncio.Future[None] | None = None
        self._router_calls: dict[str, asyncio.Future[Frame]] = {}
        self._closed: BaseException | None = None

    async def send(self, frame: Frame) -> None:
        if self._closed is not None:
            raise self._closed
        encoded = encode_frame(frame)
        size = len(encoded.encode())
        if size > self._max_frame_size:
            # The peer would close the connection on receiving it; only this
            # frame's call fails (docs/protocol.md → Frame size).
            raise ResourceExhaustedError(
                f"Not sent: {frame.kind} is {size} bytes, limit {self._max_frame_size}",
                details={"source": self._source, "reason": "frame_too_large"},
            )
        future: asyncio.Future[None] = asyncio.get_running_loop().create_future()
        pending = _PendingFrame(encoded=encoded, future=future)
        call_id = getattr(frame, "call_id", None)
        if _is_control_frame(frame) or not isinstance(call_id, str):
            self._control_queue.append(pending)
        else:
            queue = self._call_queues.get(call_id)
            if queue is None:
                queue = deque()
                self._call_queues[call_id] = queue
                self._call_order.append(call_id)
            queue.append(pending)
        if self._sender_task is None:
            self._sender_task = asyncio.create_task(
                self._send_loop(),
                name="meshcall-frame-sender",
            )
        self._send_ready.set()
        await future

    async def receive(self) -> Frame:
        """Return the next non-keepalive frame.

        Raises ``ConnectionError`` when the socket closes, when the peer stays
        silent past ``idle_timeout``, or when a keepalive ping goes unanswered.
        """
        self.start_keepalive()
        while True:
            try:
                if self._idle_timeout is None:
                    data = await self._websocket.recv()
                else:
                    async with asyncio.timeout(self._idle_timeout):
                        data = await self._websocket.recv()
            except ConnectionClosed as exc:
                if self._closed is None:
                    self._mark_failed(_closed_by(exc))
                raise self._mark_closed("WebSocket connection is closed") from exc
            except TimeoutError as exc:
                error = self._mark_closed("Peer was idle for too long")
                await self._websocket.close(1001, "idle timeout")
                raise error from exc
            frame = decode_frame(data)
            if isinstance(frame, PingFrame):
                with contextlib.suppress(ConnectionError):
                    await self.send(PongFrame(nonce=frame.nonce))
                continue
            if isinstance(frame, ServerDrainAckFrame):
                if self._drain_ack is not None and not self._drain_ack.done():
                    self._drain_ack.set_result(None)
                continue
            if isinstance(frame, PongFrame):
                if (
                    self._pending_pong is not None
                    and frame.nonce == self._pending_nonce
                    and not self._pending_pong.done()
                ):
                    self._pending_pong.set_result(None)
                continue
            if isinstance(frame, (CallResultFrame, CallErrorFrame)):
                router_future = self._router_calls.pop(frame.call_id, None)
                if router_future is not None:
                    if not router_future.done():
                        router_future.set_result(frame)
                    continue
            return frame

    async def call_router(
        self,
        service: str,
        method: str,
        payload: dict[str, Any],
        timeout: float = 5.0,
    ) -> Frame:
        """Send an unsealed control call to a built-in Router service."""
        call_id = uuid.uuid4().hex
        future: asyncio.Future[Frame] = asyncio.get_running_loop().create_future()
        self._router_calls[call_id] = future
        try:
            await self.send(
                CallOpenFrame(
                    call_id=call_id,
                    service=service,
                    method=method,
                    payload=payload,
                    timeout_ms=max(1, round(timeout * 1000)),
                )
            )
            async with asyncio.timeout(timeout):
                return await future
        finally:
            self._router_calls.pop(call_id, None)

    def drain_ack(self) -> asyncio.Future[None]:
        """Future resolved when the Router acknowledges ``server.drain``."""
        if self._drain_ack is None:
            self._drain_ack = asyncio.get_running_loop().create_future()
        return self._drain_ack

    def start_keepalive(self) -> None:
        """Begin pinging the peer. Called automatically by ``receive``."""
        if self._ping_interval is None or self._keepalive_task is not None:
            return
        if self._closed is not None:
            return
        self._keepalive_task = asyncio.create_task(
            self._keepalive_loop(),
            name="meshcall-keepalive",
        )

    @property
    def refusal(self) -> MeshCallError | None:
        """The error the peer's close status stood for (a 4401 and its reason)."""
        return self._closed.error if isinstance(self._closed, PeerClosedError) else None

    async def close(self) -> None:
        if self._closed is None:
            self._closed = ConnectionError("WebSocket connection is closed")
        tasks = [t for t in (self._sender_task, self._keepalive_task) if t]
        self._sender_task = self._keepalive_task = None
        try:
            await self._websocket.close()
        finally:
            # Even when the caller is cancelled meanwhile, no task of this
            # connection outlives it and no sender is left waiting.
            for task in tasks:
                task.cancel()
            try:
                for task in tasks:
                    await cancel_and_wait(task)
            finally:
                self._fail_pending(self._closed)
                if self._drain_ack is not None and not self._drain_ack.done():
                    self._drain_ack.set_exception(self._closed)

    def _mark_closed(self, message: str) -> BaseException:
        if self._closed is None:
            self._mark_failed(ConnectionError(message))
        assert self._closed is not None
        return self._closed

    def _mark_failed(self, error: BaseException) -> None:
        self._closed = error
        self._fail_pending(error)
        if self._drain_ack is not None and not self._drain_ack.done():
            self._drain_ack.set_exception(error)

    async def _keepalive_loop(self) -> None:
        assert self._ping_interval is not None
        timeout = self._ping_timeout if self._ping_timeout is not None else 10.0
        loop = asyncio.get_running_loop()
        while self._closed is None:
            await asyncio.sleep(self._ping_interval)
            if self._closed is not None:
                return
            nonce = uuid.uuid4().hex
            self._pending_nonce = nonce
            self._pending_pong = loop.create_future()
            try:
                await self.send(PingFrame(nonce=nonce))
                async with asyncio.timeout(timeout):
                    await self._pending_pong
            except (TimeoutError, ConnectionError):
                self._mark_closed("Peer did not answer keepalive ping")
                # Closing the socket wakes the receive loop with ConnectionClosed.
                with contextlib.suppress(Exception):
                    await self._websocket.close(1001, "keepalive timeout")
                return
            finally:
                self._pending_pong = None
                self._pending_nonce = None

    async def _send_loop(self) -> None:
        while True:
            await self._send_ready.wait()
            pending = self._next_pending()
            if pending is None:
                self._send_ready.clear()
                continue
            try:
                await self._websocket.send(pending.encoded)
            except asyncio.CancelledError:
                # close() stopped the sender mid-frame: whoever awaits this
                # frame must not wait forever.
                if not pending.future.done():
                    pending.future.set_exception(
                        self._closed
                        or ConnectionError("WebSocket connection is closed")
                    )
                raise
            except ConnectionClosed as exc:
                error = self._closed or _closed_by(exc)
                self._closed = error
                if not pending.future.done():
                    pending.future.set_exception(error)
                self._fail_pending(error)
                return
            except Exception as exc:  # noqa: BLE001
                self._closed = exc
                if not pending.future.done():
                    pending.future.set_exception(exc)
                self._fail_pending(exc)
                return
            except BaseException:
                # close() cancelled us mid-send: the frame is no longer queued,
                # so _fail_pending cannot reach it, and its sender would wait
                # forever.
                if not pending.future.done():
                    pending.future.set_exception(
                        self._closed
                        or ConnectionError("WebSocket connection is closed")
                    )
                raise
            if not pending.future.done():
                pending.future.set_result(None)

    def _next_pending(self) -> _PendingFrame | None:
        if self._control_queue:
            return self._control_queue.popleft()
        while self._call_order:
            call_id = self._call_order.popleft()
            queue = self._call_queues.get(call_id)
            if not queue:
                self._call_queues.pop(call_id, None)
                continue
            pending = queue.popleft()
            if queue:
                self._call_order.append(call_id)
            else:
                self._call_queues.pop(call_id, None)
            return pending
        return None

    def _fail_pending(self, error: BaseException) -> None:
        pending_frames = list(self._control_queue)
        self._control_queue.clear()
        for queue in self._call_queues.values():
            pending_frames.extend(queue)
        self._call_queues.clear()
        self._call_order.clear()
        for pending in pending_frames:
            if not pending.future.done():
                pending.future.set_exception(error)
        router_futures = list(self._router_calls.values())
        self._router_calls.clear()
        for router_future in router_futures:
            if not router_future.done():
                router_future.set_exception(error)


@dataclass(frozen=True)
class _PendingFrame:
    encoded: str
    future: asyncio.Future[None]


def _is_control_frame(frame: Frame) -> bool:
    return isinstance(
        frame,
        (CallCancelFrame, StreamWindowFrame, PingFrame, PongFrame),
    )
