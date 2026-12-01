"""Reference Python fixture for the conformance suite (see conformance/FIXTURE.md)."""

from __future__ import annotations

import asyncio
import os
import sys
from collections.abc import AsyncIterator
from typing import cast

from pydantic import BaseModel

from meshcall import (
    E2EPeer,
    RpcContext,
    RpcDuplex,
    RpcInputStream,
    RpcServer,
    method,
    service,
)
from meshcall.drivers import WebSocketRouterServerDriver
from meshcall.errors import MeshCallError
from meshcall.tunnel import TunnelClosed, TunnelOffer, TunnelPolicy


class Echo(BaseModel):
    value: int
    text: str


class Tag(BaseModel):
    tag: str


class Tags(BaseModel):
    tags: list[str]


class Index(BaseModel):
    index: int


class Value(BaseModel):
    value: int


class Total(BaseModel):
    total: int


class Metadata(BaseModel):
    metadata: dict[str, str]


class Ok(BaseModel):
    ok: bool = True


class Instance(BaseModel):
    instance: str


class Text(BaseModel):
    text: str


class TunnelSeen(BaseModel):
    tunnel_id: str | None
    principal: str | None
    sealed: bool


class ClosedTunnel(BaseModel):
    tunnel_id: str
    reason: str


class ClosedTunnels(BaseModel):
    closed: list[ClosedTunnel]


class Peek(BaseModel):
    sealed: bool


@service("conformance.v1.Vault")
class Vault:
    """Served through end-to-end tunnels only (require_e2e)."""

    @method(read_only=True)
    async def peek(self, ctx: RpcContext) -> Peek:
        """Whether the call came through a sealed tunnel."""
        return Peek(sealed=ctx.tunnel is not None and ctx.tunnel.sealed)


class PeerSeen(BaseModel):
    protocol: str | None
    peer_key: str | None
    pairing_id: str | None


@service("conformance.v1.Paired")
class Paired:
    """Served to end-to-end clients that authenticated themselves only."""

    @method(read_only=True)
    async def peer(self, ctx: RpcContext) -> PeerSeen:
        """The end-to-end session of this call (ctx.e2e)."""
        e2e = ctx.e2e
        return PeerSeen(
            protocol=e2e.protocol if e2e else None,
            peer_key=e2e.peer_key if e2e else None,
            pairing_id=e2e.pairing_id if e2e else None,
        )


class Peers:
    """The clients this instance accepts and its one-time pairings."""

    def __init__(self, peers: str, pairings: str) -> None:
        self.accepted = {key for key in peers.split(",") if key}
        self.pairings = dict(
            entry.split(":", 1) for entry in pairings.split(",") if entry
        )

    def psk(self, pairing_id: str) -> str | None:
        return self.pairings.get(pairing_id)

    def authorize(self, peer: E2EPeer) -> bool:
        if peer.peer_key is None:
            return False
        if peer.pairing_id is not None:
            if self.pairings.pop(peer.pairing_id, None) is None:
                return False  # spent
            self.accepted.add(peer.peer_key)
            return True
        return peer.peer_key in self.accepted


@service("conformance.v1.Targeted", targeted=True)
class Targeted:
    """A targeted service: every call must name the instance it is for."""

    @method(read_only=True)
    async def whoami(self, ctx: RpcContext) -> Instance:
        """Return the id of the instance that served the call."""
        return Instance(instance=ctx.instance_id)


@service("conformance.v1.Fixture")
class Fixture:
    """Deterministic behaviours the conformance suite drives through the Router."""

    def __init__(self) -> None:
        self.cancelled: list[str] = []
        self.invoked: list[str] = []
        self.closed: list[ClosedTunnel] = []
        self.server: RpcServer | None = None
        self.server_loop: asyncio.AbstractEventLoop | None = None

    def accept_tunnel(self, offer: TunnelOffer) -> bool:
        return offer.principal != "refuse:me"

    def tunnel_closed(self, closed: TunnelClosed) -> None:
        self.closed.append(
            ClosedTunnel(tunnel_id=closed.tunnel_id, reason=closed.reason)
        )

    @method(read_only=True)
    async def tunnel_info(self, ctx: RpcContext) -> TunnelSeen:
        """The tunnel this call arrived through (ctx.tunnel), or nulls."""
        tunnel = ctx.tunnel
        return TunnelSeen(
            tunnel_id=tunnel.id if tunnel else None,
            principal=tunnel.principal if tunnel else None,
            sealed=tunnel.sealed if tunnel else False,
        )

    @method(read_only=True)
    async def closed_tunnels(self) -> ClosedTunnels:
        """Tunnels this instance was told have closed, in order."""
        return ClosedTunnels(closed=list(self.closed))

    @method(read_only=True)
    async def echo(self, value: int, text: str) -> Echo:
        """Return the input unchanged."""
        return Echo(value=value, text=text)

    @method(idempotent=True)
    async def fail(self, code: str, message: str, retryable: bool = False) -> Ok:
        """Raise an application error with the given code."""
        raise MeshCallError(
            code, message, retryable=retryable, details={"from": "fixture"}
        )

    @method(read_only=True)
    async def bad_response(self) -> Ok:
        """Return a response that breaks this method's own contract."""
        return cast(Ok, {"ok": "not-a-bool"})

    @method(idempotent=True)
    async def slow(self, ms: int, tag: str = "") -> Tag:
        """Sleep ``ms`` milliseconds; record ``tag`` if cancelled meanwhile."""
        self.invoked.append(tag)
        try:
            await asyncio.sleep(ms / 1000)
        except asyncio.CancelledError:
            self.cancelled.append(tag)
            raise
        return Tag(tag=tag)

    @method(read_only=True)
    async def cancelled_tags(self) -> Tags:
        """Tags of slow calls that observed cancellation."""
        return Tags(tags=list(self.cancelled))

    @method(read_only=True)
    async def invoked_tags(self) -> Tags:
        """Tags of every slow call that started, in order."""
        return Tags(tags=list(self.invoked))

    @method.server_stream(read_only=True)
    async def count(self, n: int, gap_ms: int = 0) -> AsyncIterator[Index]:
        """Yield 0..n-1 with ``gap_ms`` between items."""
        for index in range(n):
            if gap_ms:
                await asyncio.sleep(gap_ms / 1000)
            yield Index(index=index)

    @method.client_stream(idempotent=True)
    async def sum(self, items: RpcInputStream[Value], offset: int = 0) -> Total:
        """Add every streamed value to ``offset``."""
        total = offset
        async for item in items:
            total += item.value
        return Total(total=total)

    @method(read_only=True)
    async def metadata_echo(self, ctx: RpcContext) -> Metadata:
        """Return the call metadata and set trailers describing it."""
        ctx.set_trailer("echoed", "yes")
        ctx.set_trailer("count", str(len(ctx.metadata)))
        return Metadata(metadata=dict(ctx.metadata))

    @method(read_only=True)
    async def big(self, bytes: int) -> Text:
        """Return a text of ``bytes`` bytes."""
        return Text(text="x" * bytes)

    @method.server_stream(read_only=True)
    async def big_items(self, bytes: int) -> AsyncIterator[Text]:
        """Yield one small item, then one of ``bytes`` bytes."""
        yield Text(text="small")
        yield Text(text="x" * bytes)

    @method.duplex(reason="conformance: answers interleave with input")
    async def chat(self, channel: RpcDuplex[Text, Text], prefix: str = "") -> None:
        """Echo each input with ``prefix``; send ``done:<inputs>`` when input ends."""
        count = 0
        async for item in channel:
            count += 1
            await channel.send(Text(text=prefix + item.text))
        await channel.send(Text(text=f"done:{count}"))

    @method.duplex(reason="conformance: output ends before input")
    async def announce(self, channel: RpcDuplex[Text, Text]) -> None:
        """Send ``hello``, close the output, then read the input to its end."""
        await channel.send(Text(text="hello"))
        await channel.close_send()
        async for _ in channel:
            pass

    @method(destructive=True)
    async def drain_self(self, delay_ms: int = 0) -> Ok:
        """Drain and stop this instance after ``delay_ms``."""

        async def later() -> None:
            await asyncio.sleep(delay_ms / 1000)
            assert self.server is not None
            await self.server.stop(drain=True, drain_timeout=30)

        # Handlers run on the service worker loop; the server belongs to the
        # loop that started it. Stopping it from here signalled that loop's
        # wait_closed() from the wrong thread, which on Windows could leave
        # the process waiting forever after the drain.
        assert self.server_loop is not None
        asyncio.run_coroutine_threadsafe(later(), self.server_loop)
        return Ok()


async def main() -> None:
    fixture = Fixture()
    url = os.environ["MESHCALL_ROUTER_URL"]
    instance = os.environ.get("MESHCALL_CONFORMANCE_INSTANCE", "fixture-1")
    ping = float(os.environ.get("MESHCALL_PING_INTERVAL_MS", "15000")) / 1000
    options = {
        "instance_id": instance,
        "ping_interval": ping,
        "ping_timeout": max(1.0, ping * 2),
    }
    if "MESHCALL_MAX_FRAME_SIZE" in os.environ:
        options["max_frame_size"] = int(os.environ["MESHCALL_MAX_FRAME_SIZE"])
    # unix:///path and pipe://NAME select the local transport.
    if url.startswith("unix://"):
        driver = WebSocketRouterServerDriver(
            unix_path=url.removeprefix("unix://"), **options
        )
    elif url.startswith("pipe://"):
        driver = WebSocketRouterServerDriver(
            pipe=url.removeprefix("pipe://"), **options
        )
    else:
        driver = WebSocketRouterServerDriver(url, **options)
    policy = TunnelPolicy(fixture.accept_tunnel, fixture.tunnel_closed)
    peers = Peers(
        os.environ.get("MESHCALL_E2E_PEERS", ""),
        os.environ.get("MESHCALL_E2E_PAIRINGS", ""),
    )
    server = RpcServer(
        services=[fixture, Targeted, Vault, Paired],
        driver=driver,
        access_log=False,
        tunnel_policies={
            "conformance.v1.Fixture": policy,
            "conformance.v1.Targeted": policy,
            "conformance.v1.Vault": TunnelPolicy(
                fixture.accept_tunnel, fixture.tunnel_closed, require_e2e=True
            ),
            "conformance.v1.Paired": TunnelPolicy(
                fixture.accept_tunnel, fixture.tunnel_closed, require_e2e_peer=True
            ),
        },
        e2e_private_key=os.environ["MESHCALL_E2E_PRIVATE_KEY"],
        authorize_e2e_peer=peers.authorize,
        e2e_pairing_psk=peers.psk,
    )
    fixture.server = server
    fixture.server_loop = asyncio.get_running_loop()
    await server.start()
    print("fixture registered", file=sys.stderr, flush=True)
    await server.wait_closed()


if __name__ == "__main__":
    asyncio.run(main())
