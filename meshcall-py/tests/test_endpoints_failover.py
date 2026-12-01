from __future__ import annotations

import asyncio
import contextlib
import json
from collections.abc import Callable
from typing import Any

from pydantic import BaseModel
from websockets.asyncio.server import ServerConnection, serve

from meshcall import ReconnectPolicy, method, service
from meshcall.client import ClientBase
from meshcall.drivers.websocket import (
    WebSocketClientDriver,
    WebSocketRouterServerDriver,
)
from meshcall.protocol import (
    CallErrorFrame,
    CallOpenFrame,
    CallResultFrame,
    HelloAckFrame,
    HelloFrame,
    PongFrame,
    ServerRegisterAckFrame,
    ServerRegisterFrame,
    decode_frame,
    encode_frame,
)
from meshcall.server import RpcServer
from meshcall.transport import (
    ENDPOINTS_SERVICE,
    filter_discovered_endpoints,
)


class PingReq(BaseModel):
    pass


class PingResp(BaseModel):
    ok: bool


@service(name="demo.v1.Echo")
class EchoService:
    @method()
    async def ping(self, req: PingReq) -> PingResp:
        _ = req
        return PingResp(ok=True)


def test_filter_discovered_endpoints() -> None:
    payload = {
        "endpoints": [
            {"url": "wss://edge1.example:8765", "node": "n1"},
            {"url": "wss://edge1-alt.example:8765", "node": "n1"},
            {"url": "ws://insecure.example:8765", "node": "n2"},
            {"url": "unix:///tmp/ignore.sock", "node": "n3"},
            {"url": "wss://edge2.example:8765", "node": "n2"},
            {"url": "wss://edge2.example:8765", "node": "n2"},
            {"url": "wss://edge3.example:8765", "node": "n3"},
        ],
        "refresh_after_seconds": 15,
    }
    filtered = filter_discovered_endpoints("wss://edge1.example:8765", payload)
    assert filtered == (
        ("wss://edge2.example:8765", "wss://edge3.example:8765"),
        15.0,
    )

    ws_filtered = filter_discovered_endpoints(
        "ws://edge1.example:8765",
        {
            "endpoints": [
                {"url": "ws://edge1.example:8765", "node": "n1"},
                {"url": "ws://edge2.example:8765", "node": "n2"},
                {"url": "wss://edge3.example:8765", "node": "n3"},
            ],
            "refresh_after_seconds": 0,
        },
    )
    assert ws_filtered == (
        ("ws://edge2.example:8765", "wss://edge3.example:8765"),
        60.0,
    )


async def _start_fake_edge(
    endpoints_fn: Callable[[], list[dict[str, Any]]],
) -> tuple[str, asyncio.Future[None], Callable[[], Any]]:
    connections: set[ServerConnection] = set()

    async def handler(ws: ServerConnection) -> None:
        connections.add(ws)
        inst_id = ""
        try:
            async for raw in ws:
                frame = decode_frame(raw)
                if isinstance(frame, HelloFrame):
                    inst_id = frame.instance_id or ""
                    await ws.send(encode_frame(HelloAckFrame(connection_id="c1")))
                elif isinstance(frame, ServerRegisterFrame):
                    await ws.send(
                        encode_frame(ServerRegisterAckFrame(instance_id=inst_id))
                    )
                elif frame.kind == "ping":
                    await ws.send(encode_frame(PongFrame(nonce=frame.nonce)))
                elif isinstance(frame, CallOpenFrame):
                    if frame.service == ENDPOINTS_SERVICE and frame.method == "list":
                        await ws.send(
                            encode_frame(
                                CallResultFrame(
                                    call_id=frame.call_id,
                                    payload={
                                        "endpoints": endpoints_fn(),
                                        "refresh_after_seconds": 60,
                                    },
                                )
                            )
                        )
                    else:
                        await ws.send(
                            encode_frame(
                                CallResultFrame(
                                    call_id=frame.call_id,
                                    payload={"ok": True},
                                )
                            )
                        )
        finally:
            connections.discard(ws)

    server = await serve(handler, "127.0.0.1", 0)
    port = server.sockets[0].getsockname()[1]
    uri = f"ws://127.0.0.1:{port}"
    closed = asyncio.get_running_loop().create_future()

    async def stop() -> None:
        server.close()
        for ws in list(connections):
            await ws.close()
        with contextlib.suppress(Exception):
            await server.wait_closed()
        if not closed.done():
            closed.set_result(None)

    _ = (CallErrorFrame, json)
    return uri, closed, stop


async def test_python_client_and_server_failover_to_discovered_edge() -> None:
    url_a = ""
    url_b = ""
    url_b, _, stop_b = await _start_fake_edge(lambda: [{"url": url_b, "node": "nb"}])
    url_a, _, stop_a = await _start_fake_edge(
        lambda: [{"url": url_a, "node": "na"}, {"url": url_b, "node": "nb"}]
    )

    policy = ReconnectPolicy(initial_delay=0.01, max_delay=0.05)
    driver = WebSocketClientDriver(url_a)
    client = ClientBase(driver, reconnect=policy)
    srv_driver = WebSocketRouterServerDriver(url_a, reconnect=policy)
    server = RpcServer(
        services=[EchoService()],
        driver=srv_driver,
    )
    try:
        await client.start()
        await server.start()

        # Wait for both client and server to discover url_b.
        deadline = asyncio.get_running_loop().time() + 2.0
        while asyncio.get_running_loop().time() < deadline:
            if driver._discovered_other == (url_b,) and srv_driver._links[
                0
            ]._discovered_other == (url_b,):
                break
            await asyncio.sleep(0.01)
        assert driver._discovered_other == (url_b,)

        # Kill edge A: wait until client drops dead connection, then failover to B.
        await stop_a()
        deadline = asyncio.get_running_loop().time() + 2.0
        while asyncio.get_running_loop().time() < deadline:
            if client._connection is None:
                break
            await asyncio.sleep(0.01)

        await client.start()
        assert driver.endpoint == url_b

        deadline = asyncio.get_running_loop().time() + 3.0
        link = srv_driver._links[0]
        while asyncio.get_running_loop().time() < deadline:
            if link.connection is not None and link.endpoint == url_b:
                break
            await asyncio.sleep(0.02)
        assert link.connection is not None and link.endpoint == url_b
    finally:
        await client.stop()
        await server.stop()
        await stop_b()
