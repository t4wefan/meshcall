from __future__ import annotations

import asyncio
import contextlib
import importlib
import inspect
import time
import uuid
from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from enum import StrEnum
from types import MappingProxyType
from typing import Any

from loguru import logger as default_logger
from pydantic import BaseModel, TypeAdapter, ValidationError

from meshcall.context import (
    TOKEN_PRINCIPAL_KEY,
    RpcContext,
    ServerCallNext,
    ServerInterceptor,
)
from meshcall.contract import (
    MethodBinding,
    get_service_contract,
    get_service_method_binding,
    get_service_warnings,
)
from meshcall.di import DependencyScope, MetaPlan
from meshcall.diagnostics import ContractWarning
from meshcall.driver import DriverBinding, ServerDriver
from meshcall.e2e import E2EPeer, SealedCall, SealingConnection
from meshcall.errors import (
    CallCancelledError,
    ContractError,
    DeadlineExceededError,
    DriverStateError,
    ErrorCode,
    InternalError,
    InvalidArgumentError,
    MeshCallError,
    PermissionDeniedError,
    ProtocolError,
    ResourceExhaustedError,
    UnauthenticatedError,
    UnavailableError,
    invalid_argument,
    invalid_response,
    violations_of,
)
from meshcall.flow import CreditWindow
from meshcall.ir import (
    BindingKind,
    MethodContract,
    ServiceContract,
    StreamKind,
    TypeRef,
)
from meshcall.logging import RpcLogger
from meshcall.protocol import (
    CallCancelFrame,
    CallErrorFrame,
    CallOpenFrame,
    CallResultFrame,
    ErrorPayload,
    Frame,
    RegisteredMethod,
    RegisteredService,
    StreamEndFrame,
    StreamItemFrame,
    StreamWindowFrame,
)
from meshcall.streams import RpcDuplex, RpcInputStream
from meshcall.transport import FrameConnection, is_frame_too_large
from meshcall.tunnel import (
    TUNNEL_HOST_SERVICE,
    E2EPairingPskHook,
    E2EPeerHook,
    TunnelHost,
    TunnelPolicy,
)
from meshcall.worker import HandlerLoop, InlineLoop, WorkerLoop, run_on_loop

INITIAL_STREAM_CREDIT = 16
_STREAM_END = object()


class ServerState(StrEnum):
    IDLE = "idle"
    STARTING = "starting"
    RUNNING = "running"
    DRAINING = "draining"
    STOPPING = "stopping"


@dataclass(frozen=True)
class RuntimeMethod:
    service_name: str
    #: The owning service requires callers to name this instance.
    targeted: bool
    contract: MethodContract
    handler: Any
    method_binding: MethodBinding
    request_type: type[BaseModel]
    response_type: Any | None
    input_type: Any | None
    output_type: Any | None


class ServerRuntime:
    def __init__(
        self,
        services: Sequence[object],
        worker: HandlerLoop,
        *,
        access_log: bool = True,
        log_level: str | int = "INFO",
        colorize: bool = False,
        logger: RpcLogger | None = None,
        interceptors: Sequence[ServerInterceptor] = (),
        max_inflight: int | None = None,
        instance_id: str = "",
        tunnel_policies: Mapping[str, TunnelPolicy] | None = None,
        e2e_private_key: str | None = None,
        authorize_e2e_peer: E2EPeerHook | None = None,
        e2e_pairing_psk: E2EPairingPskHook | None = None,
    ) -> None:
        self.worker = worker
        policies = (tunnel_policies or {}).values()
        if e2e_private_key is None and any(
            p.require_e2e or p.require_e2e_peer for p in policies
        ):
            raise ContractError("require_e2e needs e2e_private_key")
        if authorize_e2e_peer is None and any(p.require_e2e_peer for p in policies):
            # Otherwise any client key would do: the Router alone would decide.
            raise ContractError("require_e2e_peer needs authorize_e2e_peer")
        self.tunnels = TunnelHost(
            tunnel_policies or {},
            worker,
            e2e_private_key=e2e_private_key,
            authorize_e2e_peer=authorize_e2e_peer,
            e2e_pairing_psk=e2e_pairing_psk,
            instance_id=instance_id,
        )
        self.instance_id = instance_id
        self.access_log = access_log
        self.log_level = log_level
        self.colorize = colorize
        self.logger: RpcLogger = logger if logger is not None else default_logger
        self.interceptors = tuple(interceptors)
        self.max_inflight = max_inflight
        self._sessions: set[_ServerSession] = set()
        self._contracts: list[ServiceContract] = []
        self._methods: dict[tuple[str, str], RuntimeMethod] = {}
        for service in services:
            service_type = service if inspect.isclass(service) else type(service)
            contract = get_service_contract(service_type)
            if any(existing.name == contract.name for existing in self._contracts):
                raise ContractError(f"Duplicate service name: {contract.name}")
            self._contracts.append(contract)
            service_instance = None if inspect.isclass(service) else service
            method_bindings = {
                method.name: get_service_method_binding(service_type, method.name)
                for method in contract.methods
            }
            if service_instance is None and any(
                method.binding is BindingKind.INSTANCE for method in contract.methods
            ):
                try:
                    service_instance = service_type()
                except TypeError as exc:
                    raise ContractError(
                        f"Service {service_type.__qualname__} has instance RPC "
                        "methods and cannot be constructed without arguments; "
                        "pass a service instance to RpcServer"
                    ) from exc
            for method in contract.methods:
                method_binding = method_bindings[method.name]
                owner = (
                    service_type
                    if method.binding is BindingKind.STATIC
                    else service_instance
                )
                if owner is None:
                    raise ContractError(
                        f"Service {service_type.__qualname__} has no instance for "
                        f"method {method.name}"
                    )
                self._methods[(contract.name, method.name)] = RuntimeMethod(
                    service_name=contract.name,
                    targeted=contract.targeted,
                    contract=method,
                    handler=getattr(owner, method.name),
                    method_binding=method_binding,
                    request_type=method_binding.request_type,
                    response_type=(
                        method_binding.response_type
                        if method_binding.response_type is not None
                        else _resolve_optional_type(method.response)
                    ),
                    input_type=(
                        method_binding.input_type
                        if method_binding.input_type is not None
                        else _resolve_optional_type(method.input_item)
                    ),
                    output_type=(
                        method_binding.output_type
                        if method_binding.output_type is not None
                        else _resolve_optional_type(method.output_item)
                    ),
                )

    @property
    def contracts(self) -> tuple[ServiceContract, ...]:
        return tuple(self._contracts)

    def registration(self) -> tuple[RegisteredService, ...]:
        return tuple(
            RegisteredService(
                name=service.name,
                methods=tuple(
                    RegisteredMethod(
                        name=method.name,
                        stream=method.stream,
                        balance=method.balance,
                    )
                    for method in service.methods
                ),
                contract=service.model_dump(mode="json", by_alias=True),
                targeted=service.targeted,
            )
            for service in self._contracts
        )

    async def serve_connection(
        self, connection: FrameConnection, *, from_router: bool = False
    ) -> None:
        """Serve calls on one connection.

        ``from_router`` marks a registration with a Router: only a Router
        offers tunnels and sets tunnel metadata, so a direct caller can do
        neither.
        """
        session = _ServerSession(
            self,
            connection,
            self._methods,
            self.worker,
            access_log=self.access_log,
            log_level=self.log_level,
            colorize=self.colorize,
            logger=self.logger,
            interceptors=self.interceptors,
            from_router=from_router,
        )
        self._sessions.add(session)
        try:
            while True:
                try:
                    frame = await connection.receive()
                except ProtocolError as exc:
                    # Fail only the named call when a malformed frame can still
                    # be attributed to one; otherwise the connection is unsafe.
                    if exc.call_id is None:
                        raise
                    await session.reject_frame(exc.call_id, exc)
                    continue
                await session.handle(frame)
        except (ConnectionError, ProtocolError):
            pass
        finally:
            self._sessions.discard(session)
            await session.close()

    def active_calls(self) -> int:
        """Calls currently executing across every connection."""
        return sum(len(session.calls) for session in self._sessions)

    async def wait_idle(self, timeout: float) -> bool:
        """Wait until no call is in flight; False if ``timeout`` elapsed first."""
        deadline = time.monotonic() + timeout
        while self.active_calls() > 0:
            if time.monotonic() >= deadline:
                return False
            await asyncio.sleep(0.02)
        return True


def _frame_rejected(exc: Exception) -> UnauthenticatedError:
    return UnauthenticatedError(
        f"Sealed frame rejected: {exc}",
        details={"source": "server", "reason": "e2e_frame_rejected"},
    )


class _ServerSession:
    def __init__(
        self,
        runtime: ServerRuntime,
        connection: FrameConnection,
        methods: dict[tuple[str, str], RuntimeMethod],
        worker: HandlerLoop,
        *,
        access_log: bool,
        log_level: str | int,
        colorize: bool,
        logger: RpcLogger,
        interceptors: tuple[ServerInterceptor, ...] = (),
        from_router: bool = False,
    ) -> None:
        self.runtime = runtime
        self.from_router = from_router
        self.connection = connection
        self.methods = methods
        self.worker = worker
        self.access_log = access_log
        self.log_level = log_level
        self.colorize = colorize
        self.logger = logger
        self.interceptors = interceptors
        self.calls: dict[str, _ServerCall] = {}
        self._tunnel_tasks: set[asyncio.Task[None]] = set()

    async def handle(self, frame: Frame) -> None:
        if isinstance(frame, CallOpenFrame):
            if frame.service == TUNNEL_HOST_SERVICE and self.from_router:
                # The Router's own calls: answered by the runtime, outside
                # max_inflight and the access log.
                task = asyncio.create_task(self._tunnel_call(frame))
                self._tunnel_tasks.add(task)
                task.add_done_callback(self._tunnel_tasks.discard)
                return
            await self._open(frame)
            return
        call_id = getattr(frame, "call_id", None)
        if not isinstance(call_id, str):
            return
        call = self.calls.get(call_id)
        if call is None:
            return
        if isinstance(frame, StreamItemFrame):
            if call.sealed is not None:
                try:
                    opened = call.sealed.open(frame)
                except ValueError as exc:
                    await call._application_failure(_frame_rejected(exc))
                    return
                assert isinstance(opened, StreamItemFrame)
                frame = opened
            await call.receive_item(frame)
        elif isinstance(frame, StreamEndFrame):
            await call.receive_end(frame)
        elif isinstance(frame, StreamWindowFrame):
            await call.receive_window(frame)
        elif isinstance(frame, CallCancelFrame):
            call.cancel(frame.reason)

    async def _open(self, frame: CallOpenFrame) -> None:
        started_at = time.perf_counter()
        sealed, frame, refusal = self._unseal(frame)
        if refusal is not None:
            with contextlib.suppress(ConnectionError):
                await self.connection.send(
                    CallErrorFrame(
                        call_id=frame.call_id,
                        error=ErrorPayload(
                            code=refusal.code,
                            message=refusal.message,
                            retryable=refusal.retryable,
                            details=refusal.details,
                        ),
                    )
                )
            return
        if frame.call_id in self.calls:
            try:
                await self.connection.send(
                    _error_frame(
                        frame.call_id,
                        ErrorCode.PROTOCOL_ERROR,
                        "Duplicate call_id",
                    )
                )
            finally:
                _log_access(
                    self.logger,
                    enabled=self.access_log,
                    call_id=frame.call_id,
                    service=frame.service,
                    method=frame.method,
                    started_at=started_at,
                    status=ErrorCode.PROTOCOL_ERROR.value,
                    level=self.log_level,
                    colorize=self.colorize,
                )
            return
        if self.runtime.max_inflight is not None and (
            self.runtime.active_calls() >= self.runtime.max_inflight
        ):
            try:
                await self.connection.send(
                    CallErrorFrame(
                        call_id=frame.call_id,
                        error=ErrorPayload(
                            code=ErrorCode.RESOURCE_EXHAUSTED,
                            message="Instance is at its max_inflight",
                            retryable=True,
                            details={"source": "server", "reason": "overloaded"},
                        ),
                    )
                )
            finally:
                _log_access(
                    self.logger,
                    enabled=self.access_log,
                    call_id=frame.call_id,
                    service=frame.service,
                    method=frame.method,
                    started_at=started_at,
                    status=ErrorCode.RESOURCE_EXHAUSTED.value,
                    level=self.log_level,
                    colorize=self.colorize,
                )
            return
        method = self.methods.get((frame.service, frame.method))
        if method is None:
            try:
                await self.connection.send(
                    _error_frame(
                        frame.call_id,
                        ErrorCode.METHOD_NOT_FOUND,
                        f"Unknown method {frame.service}.{frame.method}",
                    )
                )
            finally:
                if not frame.service.startswith("meshcall.router."):
                    _log_access(
                        self.logger,
                        enabled=self.access_log,
                        call_id=frame.call_id,
                        service=frame.service,
                        method=frame.method,
                        started_at=started_at,
                        status=ErrorCode.METHOD_NOT_FOUND.value,
                        level=self.log_level,
                        colorize=self.colorize,
                    )
            return
        # Targeting, applied the same way the Router does (protocol.md →
        # Targeted calls), so direct and routed services behave alike.
        rejection: MeshCallError | None = None
        if self.runtime.tunnels.requires_peer(frame.service) and (
            sealed is None or sealed.session.peer_key is None
        ):
            # Checked here, whatever the Router allowed: not through a plain
            # tunnel, an NK session or without a tunnel at all.
            rejection = PermissionDeniedError(
                f"{frame.service} serves authenticated end-to-end clients only",
                details={"source": "server", "reason": "e2e_peer_required"},
            )
        elif (
            frame.instance_id is not None
            and frame.instance_id != self.runtime.instance_id
        ):
            rejection = UnavailableError(
                f"Instance {frame.instance_id} is not this server ({self.runtime.instance_id})",
                details={
                    "source": "server",
                    "reason": "instance_unknown",
                    "instance_id": frame.instance_id,
                },
            )
        elif method.targeted and frame.instance_id is None:
            rejection = InvalidArgumentError(
                f"{frame.service} is a targeted service: call.open needs instance_id",
                details={"source": "server", "reason": "instance_required"},
            )
        elif (
            method.contract.stream is StreamKind.DUPLEX
            and frame.idempotency_key is not None
        ):
            rejection = InvalidArgumentError(
                "Duplex calls are never replayed and take no idempotency key",
                details={"source": "server", "reason": "idempotency_key_on_duplex"},
            )
        if rejection is not None:
            try:
                await self.connection.send(
                    CallErrorFrame(
                        call_id=frame.call_id,
                        error=ErrorPayload(
                            code=rejection.code,
                            message=rejection.message,
                            retryable=rejection.retryable,
                            details=rejection.details,
                        ),
                    )
                )
            finally:
                _log_access(
                    self.logger,
                    enabled=self.access_log,
                    call_id=frame.call_id,
                    service=frame.service,
                    method=frame.method,
                    started_at=started_at,
                    status=rejection.code,
                    level=self.log_level,
                    colorize=self.colorize,
                )
            return
        call = _ServerCall(self, frame, method, sealed)
        self.calls[frame.call_id] = call
        call.start()

    def _unseal(
        self, frame: CallOpenFrame
    ) -> tuple[SealedCall | None, CallOpenFrame, MeshCallError | None]:
        """Open an end-to-end sealed call.open; on a sealed tunnel a plain
        call is refused here too, whatever the Router let through."""
        if not self.from_router:
            return None, frame, None
        tunnel = self.runtime.tunnels.lookup(frame.metadata)
        if not frame.e2e_session:
            if tunnel is not None and tunnel.sealed:
                return (
                    None,
                    frame,
                    PermissionDeniedError(
                        "This tunnel carries end-to-end sealed calls only",
                        details={"source": "server", "reason": "tunnel_e2e_required"},
                    ),
                )
            return None, frame, None
        session = (
            self.runtime.tunnels.sessions.find(tunnel.id, frame.e2e_session)
            if tunnel is not None
            else None
        )
        unknown = UnauthenticatedError(
            "Unknown end-to-end session; handshake again",
            details={"source": "server", "reason": "e2e_session_unknown"},
        )
        if session is None:
            return None, frame, unknown
        sealed = SealedCall(session, frame.service, frame.method)
        try:
            opened = sealed.open(frame)
        except ValueError as exc:
            # The session is good; this frame was changed on the way.
            return None, frame, _frame_rejected(exc)
        assert isinstance(opened, CallOpenFrame)
        return sealed, opened, None

    async def _tunnel_call(self, frame: CallOpenFrame) -> None:
        try:
            result = await self.runtime.tunnels.handle(
                frame.method, frame.payload, frame.metadata
            )
            reply: CallResultFrame | CallErrorFrame = CallResultFrame(
                call_id=frame.call_id, payload=result
            )
        except MeshCallError as exc:
            reply = CallErrorFrame(
                call_id=frame.call_id,
                error=ErrorPayload(
                    code=exc.code,
                    message=exc.message,
                    retryable=exc.retryable,
                    details=exc.details,
                ),
            )
        except Exception as exc:  # noqa: BLE001
            self.logger.warning(  # noqa: PLE1205
                "Tunnel {} failed: {}", frame.method, exc
            )
            reply = _error_frame(
                frame.call_id, ErrorCode.INTERNAL, "Tunnel request failed"
            )
        with contextlib.suppress(ConnectionError):
            await self.connection.send(reply)

    def remove(self, call: _ServerCall) -> None:
        if self.calls.get(call.call_id) is call:
            self.calls.pop(call.call_id, None)

    async def reject_frame(self, call_id: str, error: ProtocolError) -> None:
        """Answer a malformed frame for ``call_id`` without dropping the peer."""
        call = self.calls.get(call_id)
        if call is not None:
            await call._application_failure(error)
            return
        with contextlib.suppress(ConnectionError):
            await self.connection.send(
                _error_frame(call_id, ErrorCode.PROTOCOL_ERROR, error.message)
            )

    async def close(self) -> None:
        calls = tuple(self.calls.values())
        self.calls.clear()
        for call in calls:
            call.cancel("connection_closed")
        if calls:
            await asyncio.gather(
                *(call.wait() for call in calls),
                return_exceptions=True,
            )


class _ServerCall:
    def __init__(
        self,
        session: _ServerSession,
        open_frame: CallOpenFrame,
        method: RuntimeMethod,
        sealed: SealedCall | None = None,
    ) -> None:
        self.session = session
        self.sealed = sealed
        self.connection: FrameConnection | SealingConnection = (
            session.connection
            if sealed is None
            else SealingConnection(session.connection, sealed)
        )
        self.open_frame = open_frame
        self.call_id = open_frame.call_id
        self.method = method
        self.rpc_loop = asyncio.get_running_loop()
        self.input_queue: asyncio.Queue[Any] = asyncio.Queue()
        self.send_credit = CreditWindow()
        self.input_allowance = 0
        self.input_sequence = 0
        self.output_sequence = 0
        self.input_closed = False
        self.output_closed = False
        self.terminal = False
        self._terminal_lock = asyncio.Lock()
        self.logger = session.logger.bind(
            meshcall_service=method.service_name,
            meshcall_method=method.contract.name,
            meshcall_call_id=self.call_id,
        )
        self.started_at = time.perf_counter()
        self.timeout = (
            open_frame.timeout_ms / 1000 if open_frame.timeout_ms is not None else None
        )
        self.idle_timeout = (
            open_frame.idle_timeout_ms / 1000
            if open_frame.idle_timeout_ms is not None
            else None
        )
        tunnel = (
            session.runtime.tunnels.lookup(open_frame.metadata)
            if session.from_router
            else None
        )
        self.context = RpcContext(
            call_id=self.call_id,
            service=method.service_name,
            method=method.contract.name,
            metadata=MappingProxyType(dict(open_frame.metadata or {})),
            logger=self.logger,
            idempotency_key=open_frame.idempotency_key,
            instance_id=session.runtime.instance_id,
            tunnel=tunnel,
            e2e=(
                E2EPeer(
                    protocol=sealed.session.protocol,
                    session=sealed.session.id,
                    tunnel=tunnel,
                    peer_key=sealed.session.peer_key,
                    pairing_id=sealed.session.pairing_id,
                )
                if sealed is not None
                else None
            ),
            token_principal=(
                open_frame.metadata.get(TOKEN_PRINCIPAL_KEY)
                if session.from_router and open_frame.metadata
                else None
            ),
            _deadline=(
                time.monotonic() + self.timeout if self.timeout is not None else None
            ),
        )
        self._idle_handle: asyncio.TimerHandle | None = None
        self._task: asyncio.Task[None] | None = None

    def start(self) -> None:
        self._task = asyncio.create_task(
            self._run(),
            name=f"meshcall-server-{self.call_id}",
        )
        self._task.add_done_callback(lambda _: self.session.remove(self))

    async def wait(self) -> None:
        if self._task is not None:
            await self._task

    def cancel(self, reason: str) -> None:
        if self._task is not None and not self._task.done():
            self._task.cancel(reason)

    async def receive_item(self, frame: StreamItemFrame) -> None:
        if frame.direction != "client":
            await self._protocol_failure("Client sent a server-direction item")
            return
        if self.method.input_type is None or self.input_closed:
            await self._protocol_failure("Call does not accept input stream items")
            return
        if self.input_allowance <= 0:
            await self._protocol_failure("Input stream exceeded granted credit")
            return
        if frame.sequence != self.input_sequence:
            await self._protocol_failure(
                f"Expected client sequence {self.input_sequence}, got {frame.sequence}"
            )
            return
        self.input_allowance -= 1
        self.input_sequence += 1
        self._arm_idle()
        await self.input_queue.put(frame.payload)

    async def receive_end(self, frame: StreamEndFrame) -> None:
        if frame.direction != "client" or self.method.input_type is None:
            await self._protocol_failure("Invalid input stream end")
            return
        if not self.input_closed:
            self.input_closed = True
            self._disarm_idle()
            await self.input_queue.put(_STREAM_END)

    def _arm_idle(self) -> None:
        """(Re)start the gap timer for the client's input stream."""
        self._disarm_idle()
        if self.idle_timeout is None or self.input_closed or self.terminal:
            return
        self._idle_handle = self.rpc_loop.call_later(
            self.idle_timeout, self._on_idle_timeout
        )

    def _disarm_idle(self) -> None:
        if self._idle_handle is not None:
            self._idle_handle.cancel()
            self._idle_handle = None

    def _on_idle_timeout(self) -> None:
        self._idle_handle = None
        error = DeadlineExceededError(
            "Input stream idle timeout",
            details={"source": "server", "reason": "idle"},
        )
        self.rpc_loop.create_task(self._application_failure(error))

    async def receive_window(self, frame: StreamWindowFrame) -> None:
        if frame.direction != "server" or self.method.output_type is None:
            await self._protocol_failure("Invalid output stream window")
            return
        await self.send_credit.grant(frame.credit)

    async def input_consumed(self) -> None:
        if not self.input_closed and not self.terminal:
            self.input_allowance += 1
            await self.connection.send(
                StreamWindowFrame(
                    call_id=self.call_id,
                    direction="client",
                    credit=1,
                )
            )

    async def next_input_payload(self) -> Any:
        value = await self.input_queue.get()
        if value is not _STREAM_END:
            await self.input_consumed()
        return value

    async def send_output_payload(self, payload: Any) -> None:
        if self.method.output_type is None or self.output_closed:
            raise ProtocolError("Call output stream is closed")
        if self.terminal:
            raise CallCancelledError("Call is closed")
        await self.send_credit.acquire()
        if self.terminal:
            raise CallCancelledError("Call is closed")
        try:
            await self.connection.send(
                StreamItemFrame(
                    call_id=self.call_id,
                    direction="server",
                    sequence=self.output_sequence,
                    payload=payload,
                )
            )
        except ResourceExhaustedError as exc:
            if is_frame_too_large(exc):
                # The call ends with this error even if the handler goes on.
                await self._send_error(exc)
            raise
        self.output_sequence += 1

    async def close_output(self) -> None:
        if self.method.output_type is not None and not self.output_closed:
            self.output_closed = True
            await self.connection.send(
                StreamEndFrame(call_id=self.call_id, direction="server")
            )

    async def _run(self) -> None:
        try:
            if self.method.input_type is not None:
                self.input_allowance = INITIAL_STREAM_CREDIT
                await self.connection.send(
                    StreamWindowFrame(
                        call_id=self.call_id,
                        direction="client",
                        credit=INITIAL_STREAM_CREDIT,
                    )
                )
                self._arm_idle()
            # The budget is relative and measured on the monotonic clock from
            # the moment this peer processed call.open.
            async with asyncio.timeout(self.timeout):
                payload = await self.session.worker.run(self._execute_worker())
            await self.close_output()
            await self._send_result(payload)
        except TimeoutError:
            await self._send_error(
                DeadlineExceededError(
                    "Call deadline exceeded",
                    details={"source": "server"},
                )
            )
        except asyncio.CancelledError:
            await self._send_error(CallCancelledError("Call was cancelled"))
        except MeshCallError as exc:
            await self._send_error(exc)
        except ValidationError as exc:
            # The handler built an invalid model itself: a service bug, not
            # the caller's. Keep the detail local; see protocol.md → Errors.
            self.logger.error(  # noqa: PLE1205
                "Handler {}.{} raised a validation error: {}",
                self.method.service_name,
                self.method.contract.name,
                violations_of(exc),
            )
            await self._send_error(invalid_response("invalid_response"))
        except Exception:
            self.logger.exception(  # noqa: PLE1205
                "Unhandled exception in {}.{}",
                self.method.service_name,
                self.method.contract.name,
            )
            await self._send_error(InternalError("Internal service error"))
        finally:
            self._disarm_idle()
            error = CallCancelledError("Call is closed")
            await self.send_credit.close(error)

    async def _execute_worker(self) -> Any:
        try:
            request = self.method.request_type.model_validate(self.open_frame.payload)
        except ValidationError as exc:
            raise invalid_argument(exc, "request") from None

        async def invoke() -> Any:
            return await self._invoke_handler(request)

        call_next: ServerCallNext = invoke
        for interceptor in reversed(self.session.interceptors):
            call_next = _bind_interceptor(interceptor, self.context, request, call_next)
        result = await call_next()
        if self.method.response_type is None:
            return None
        try:
            validated = _validate_value(self.method.response_type, result)
        except ValidationError as exc:
            raise self._invalid_output(exc, "invalid_response") from None
        return _dump_value(self.method.response_type, validated)

    def _invalid_output(self, exc: ValidationError, reason: str) -> InternalError:
        """A response or output item broke the contract: log here, hide there."""
        self.logger.error(  # noqa: PLE1205
            "{}.{} produced an invalid {}: {}",
            self.method.service_name,
            self.method.contract.name,
            "response" if reason == "invalid_response" else "output item",
            violations_of(exc),
        )
        return invalid_response(reason)

    async def _invoke_handler(self, request: BaseModel) -> Any:
        """Run the handler to completion, streaming every output item."""
        async with DependencyScope(context=self.context, logger=self.logger) as scope:
            injected: dict[str, Any] = {}
            plans = self.method.method_binding.injected_parameters
            for name, plan in plans.items():
                if isinstance(plan, MetaPlan):
                    injected[name] = await scope.resolve(plan)
            for name, plan in plans.items():
                if not isinstance(plan, MetaPlan):
                    injected[name] = await scope.resolve(plan)
            kind = self.method.contract.stream
            if kind is StreamKind.UNARY:
                args, kwargs = self.method.method_binding.arguments(
                    request,
                    logger=self.logger,
                    context=self.context,
                    injected=injected,
                )
                return await self.method.handler(*args, **kwargs)
            if kind is StreamKind.SERVER:
                args, kwargs = self.method.method_binding.arguments(
                    request,
                    logger=self.logger,
                    context=self.context,
                    injected=injected,
                )
                iterator = self.method.handler(*args, **kwargs)
                async for item in iterator:
                    await self._send_worker_output(item)
                return None
            inbound = _ServerInputStream(self)
            if kind is StreamKind.CLIENT:
                args, kwargs = self.method.method_binding.arguments(
                    request,
                    inbound,
                    logger=self.logger,
                    context=self.context,
                    injected=injected,
                )
                return await self.method.handler(*args, **kwargs)
            channel = _ServerDuplex(self)
            args, kwargs = self.method.method_binding.arguments(
                request,
                channel,
                logger=self.logger,
                context=self.context,
                injected=injected,
            )
            return await self.method.handler(*args, **kwargs)

    async def _send_worker_output(self, item: Any) -> None:
        output_type = self.method.output_type
        if output_type is None:
            raise ProtocolError("Call does not declare an output stream")
        try:
            validated = _validate_value(output_type, item)
        except ValidationError as exc:
            raise self._invalid_output(exc, "invalid_output_item") from None
        payload = _dump_value(output_type, validated)
        await self._run_on_rpc(self.send_output_payload(payload))

    async def _run_on_rpc(self, coroutine: Any) -> Any:
        return await run_on_loop(self.rpc_loop, coroutine)

    async def _send_result(self, payload: Any) -> None:
        await self._send_terminal(
            CallResultFrame(
                call_id=self.call_id,
                payload=payload,
                metadata=self._trailers(),
            )
        )

    async def _send_error(self, error: MeshCallError) -> None:
        await self._send_terminal(
            CallErrorFrame(
                call_id=self.call_id,
                error=ErrorPayload(
                    code=error.code,
                    message=error.message,
                    retryable=error.retryable,
                    details=error.details,
                ),
                metadata=self._trailers(),
            )
        )

    def _trailers(self) -> dict[str, str] | None:
        trailers = dict(self.context.trailers)
        return trailers or None

    async def _send_terminal(self, frame: CallResultFrame | CallErrorFrame) -> None:
        async with self._terminal_lock:
            if self.terminal:
                return
            self.terminal = True
            try:
                await self.connection.send(frame)
            except ConnectionError:
                pass
            except ResourceExhaustedError as exc:
                if not is_frame_too_large(exc):
                    raise
                self.logger.error(  # noqa: PLE1205
                    "{}.{} produced a terminal frame over the size limit: {}",
                    self.method.service_name,
                    self.method.contract.name,
                    exc.message,
                )
                frame = CallErrorFrame(
                    call_id=self.call_id,
                    error=ErrorPayload(
                        code=exc.code,
                        message=exc.message,
                        retryable=False,
                        details=exc.details,
                    ),
                )
                with contextlib.suppress(ConnectionError):
                    await self.connection.send(frame)
            finally:
                _log_access(
                    self.logger,
                    enabled=self.session.access_log,
                    call_id=self.call_id,
                    service=self.method.service_name,
                    method=self.method.contract.name,
                    started_at=self.started_at,
                    status=(
                        "ok" if isinstance(frame, CallResultFrame) else frame.error.code
                    ),
                    level=self.session.log_level,
                    colorize=self.session.colorize,
                )

    async def _protocol_failure(self, message: str) -> None:
        await self._application_failure(ProtocolError(message))

    async def _application_failure(self, error: MeshCallError) -> None:
        await self._send_error(error)
        self.cancel(error.message)


class _ServerInputStream(RpcInputStream[Any]):
    def __init__(self, call: _ServerCall) -> None:
        self.call = call

    def __aiter__(self) -> _ServerInputStream:
        return self

    async def __anext__(self) -> Any:
        value = await run_on_loop(self.call.rpc_loop, self.call.next_input_payload())
        if value is _STREAM_END:
            raise StopAsyncIteration
        if isinstance(value, BaseException):
            raise value
        input_type = self.call.method.input_type
        if input_type is None:
            raise ProtocolError("Call does not declare an input stream")
        try:
            return _validate_value(input_type, value)
        except ValidationError as exc:
            raise invalid_argument(exc, "input_item") from None


class _ServerDuplex(_ServerInputStream, RpcDuplex[Any, Any]):
    async def send(self, item: Any) -> None:
        await self.call._send_worker_output(item)

    async def close_send(self) -> None:
        await self.call._run_on_rpc(self.call.close_output())


class RpcServer:
    def __init__(
        self,
        *,
        services: Sequence[object],
        driver: ServerDriver,
        access_log: bool = True,
        log_level: str | int = "INFO",
        colorize: bool = False,
        logger: RpcLogger | None = None,
        interceptors: Sequence[ServerInterceptor] = (),
        max_inflight: int | None = None,
        tunnel_policies: Mapping[str, TunnelPolicy] | None = None,
        e2e_private_key: str | None = None,
        authorize_e2e_peer: E2EPeerHook | None = None,
        e2e_pairing_psk: E2EPairingPskHook | None = None,
        isolate_handlers: bool = False,
    ) -> None:
        if max_inflight is not None and max_inflight < 1:
            raise ValueError("max_inflight must be positive")
        self.max_inflight = max_inflight
        self.isolate_handlers = isolate_handlers
        self.tunnel_policies = dict(tunnel_policies or {})
        self.e2e_private_key = e2e_private_key
        self.authorize_e2e_peer = authorize_e2e_peer
        self.e2e_pairing_psk = e2e_pairing_psk
        self._services = list(services)
        self.driver = driver
        self.access_log = access_log
        self.log_level = log_level
        self.colorize = colorize
        self.logger: RpcLogger = logger if logger is not None else default_logger
        self.interceptors = tuple(interceptors)
        self.owner_id = uuid.uuid4().hex
        self.state = ServerState.IDLE
        self._state_lock = asyncio.Lock()
        self._binding: DriverBinding | None = None
        self._runtime: ServerRuntime | None = None
        self._worker: HandlerLoop | None = None
        self._closed = asyncio.Event()
        self._closed.set()

    @property
    def instance_id(self) -> str:
        """This instance's id, as registered with Routers and seen by callers."""
        return self.driver.instance_id

    def include(self, service: object) -> None:
        if self.state is not ServerState.IDLE:
            raise DriverStateError("Services are frozen after server start begins")
        self._services.append(service)

    async def start(self) -> None:
        async with self._state_lock:
            if self.state is ServerState.RUNNING:
                return
            if self.state is not ServerState.IDLE:
                raise DriverStateError(f"Cannot start server in state {self.state}")
            self.state = ServerState.STARTING
            self._closed.clear()
            binding: DriverBinding | None = None
            worker: HandlerLoop | None = None
            try:
                binding = self.driver.acquire_binding(self.owner_id)
                self._binding = binding
                worker = (
                    WorkerLoop(name=f"meshcall-worker-{self.owner_id[:8]}")
                    if self.isolate_handlers
                    else InlineLoop()
                )
                await worker.start()
                runtime = ServerRuntime(
                    tuple(self._services),
                    worker,
                    access_log=self.access_log,
                    log_level=self.log_level,
                    colorize=self.colorize,
                    logger=self.logger,
                    interceptors=self.interceptors,
                    max_inflight=self.max_inflight,
                    instance_id=self.driver.instance_id,
                    tunnel_policies=self.tunnel_policies,
                    e2e_private_key=self.e2e_private_key,
                    authorize_e2e_peer=self.authorize_e2e_peer,
                    e2e_pairing_psk=self.e2e_pairing_psk,
                )
                await self.driver.start(binding, runtime)
            except BaseException:
                if worker is not None:
                    await worker.stop()
                if binding is not None:
                    self.driver.release_binding(binding)
                self._binding = None
                self.state = ServerState.IDLE
                self._closed.set()
                raise
            self._runtime = runtime
            self._worker = worker
            self.state = ServerState.RUNNING
            _log_contract_warnings(self.logger, self._services)

    async def stop(self, *, drain: bool = False, drain_timeout: float = 30.0) -> None:
        """Stop the server.

        With ``drain=True`` the server first stops taking new calls (leaving the
        Router pool or closing the listener) and waits up to ``drain_timeout``
        seconds for in-flight calls to finish, so a rolling restart fails no
        request. Calls still running after the timeout are cancelled as usual.
        """
        async with self._state_lock:
            if self.state is ServerState.IDLE:
                return
            if self.state is not ServerState.RUNNING or self._binding is None:
                raise DriverStateError(f"Cannot stop server in state {self.state}")
            binding = self._binding
            worker = self._worker
            runtime = self._runtime
            if drain and runtime is not None:
                self.state = ServerState.DRAINING
                try:
                    await self.driver.drain(binding, runtime, timeout=drain_timeout)
                except Exception as exc:  # noqa: BLE001
                    self.logger.warning(  # noqa: PLE1205
                        "Drain did not complete cleanly: {}", exc
                    )
            self.state = ServerState.STOPPING
            try:
                await self.driver.stop(binding)
            finally:
                try:
                    if worker is not None:
                        await worker.stop()
                finally:
                    self.driver.release_binding(binding)
                    self._binding = None
                    self._runtime = None
                    self._worker = None
                    self.state = ServerState.IDLE
                    self._closed.set()

    async def wait_closed(self) -> None:
        await self._closed.wait()

    async def wait_refused(self) -> MeshCallError:
        """Resolves once every Router refused this instance's credentials, so
        it can no longer register anywhere; the links stopped reconnecting."""
        return await self.driver.wait_refused()

    async def run(self) -> None:
        """Serve until stopped; raises when every Router refuses the credentials."""
        await self.start()
        closed = asyncio.create_task(self.wait_closed())
        refused = asyncio.create_task(self.wait_refused())
        try:
            done, _ = await asyncio.wait(
                {closed, refused}, return_when=asyncio.FIRST_COMPLETED
            )
        finally:
            closed.cancel()
            refused.cancel()
        if refused in done:
            await self.stop()
            raise refused.result()


def _log_contract_warnings(logger: Any, services: Sequence[object]) -> None:
    """One summarised block per start; details were already warned at import."""
    findings: list[ContractWarning] = []
    for service in services:
        service_type = service if inspect.isclass(service) else type(service)
        findings.extend(get_service_warnings(service_type))
    if not findings:
        return
    by_code: dict[str, int] = {}
    for finding in findings:
        by_code[finding.code] = by_code.get(finding.code, 0) + 1
    summary = ", ".join(f"{code}×{count}" for code, count in sorted(by_code.items()))
    logger.warning(  # noqa: PLE1205
        "{} contract warning(s) ({}); run `meshcall check` for details and hints, "
        "or set MESHCALL_STRICT=1 to fail on them",
        len(findings),
        summary,
    )


def _log_access(
    logger: Any,
    *,
    enabled: bool,
    call_id: str,
    service: str,
    method: str,
    started_at: float,
    status: str,
    level: str | int,
    colorize: bool,
) -> None:
    if not enabled:
        return
    level = _access_level(status, level)
    message = (
        "<level>RPC call {}.{} status={} duration_ms={:.2f} call_id={}</level>"
        if colorize
        else "RPC call {}.{} status={} duration_ms={:.2f} call_id={}"
    )
    logger.opt(colors=colorize).log(
        level,
        message,
        service,
        method,
        status,
        (time.perf_counter() - started_at) * 1000,
        call_id,
    )


#: Codes that mean the service itself misbehaved; everything else non-ok is
#: the caller's or the network's doing.
_SERVER_FAULTS = frozenset({ErrorCode.INTERNAL.value, ErrorCode.PROTOCOL_ERROR.value})


def _access_level(status: str, configured: str | int) -> str | int:
    """Successful calls log at the configured level, failures stand out."""
    if status == "ok":
        return configured
    return "ERROR" if status in _SERVER_FAULTS else "WARNING"


def _bind_interceptor(
    interceptor: ServerInterceptor,
    context: RpcContext,
    request: Any,
    call_next: ServerCallNext,
) -> ServerCallNext:
    async def bound() -> Any:
        return await interceptor(context, request, call_next)

    return bound


def _validate_value(target_type: Any, value: Any) -> Any:
    if inspect.isclass(target_type) and issubclass(target_type, BaseModel):
        return target_type.model_validate(value)
    return TypeAdapter(target_type).validate_python(value)


def _dump_value(target_type: Any, value: Any) -> Any:
    if isinstance(value, BaseModel):
        return value.model_dump(mode="json", by_alias=True)
    return TypeAdapter(target_type).dump_python(value, mode="json", by_alias=True)


def _resolve_optional_type(ref: TypeRef | None) -> Any | None:
    return _resolve_type(ref) if ref is not None else None


def _resolve_type(ref: TypeRef) -> Any:
    value: Any = importlib.import_module(ref.module)
    for part in ref.qualname.split("."):
        value = getattr(value, part)
    if inspect.isclass(value) and issubclass(value, BaseModel):
        return value
    try:
        TypeAdapter(value).json_schema()
        return value
    except Exception as exc:
        raise ContractError(
            f"Contract type {ref.module}.{ref.qualname} is invalid"
        ) from exc


def _error_frame(
    call_id: str,
    code: ErrorCode,
    message: str,
) -> CallErrorFrame:
    return CallErrorFrame(
        call_id=call_id,
        error=ErrorPayload(code=code, message=message),
    )
