package io.github.t4wefan.meshcall

import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.boolean
import kotlinx.serialization.json.buildJsonArray
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.put
import okhttp3.OkHttpClient
import okhttp3.Protocol
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import java.io.IOException
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.Executors
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertTrue

class EndpointsTest {

    @Test
    fun filterDiscoveredEndpointsExcludesActiveNodeAndNeverDowngradesTls() {
        val wssPayload = buildJsonObject {
            put(
                "endpoints",
                buildJsonArray {
                    add(buildJsonObject { put("url", "wss://edge1.example:8765"); put("node", "n1") })
                    add(buildJsonObject { put("url", "wss://edge1-alt.example:8765"); put("node", "n1") })
                    add(buildJsonObject { put("url", "ws://insecure.example:8765"); put("node", "n2") })
                    add(buildJsonObject { put("url", "unix:///tmp/ignore.sock"); put("node", "n3") })
                    add(buildJsonObject { put("url", "wss://edge2.example:8765"); put("node", "n2") })
                    add(buildJsonObject { put("url", "wss://edge2.example:8765"); put("node", "n2") })
                    add(buildJsonObject { put("url", "wss://edge3.example:8765"); put("node", "n3") })
                },
            )
            put("refresh_after_seconds", 15)
        }
        assertEquals(
            DiscoveredEndpoints(
                others = listOf("wss://edge2.example:8765", "wss://edge3.example:8765"),
                refreshAfterMs = 15_000L,
            ),
            filterDiscoveredEndpoints("wss://edge1.example:8765", wssPayload),
        )

        val wsPayload = buildJsonObject {
            put(
                "endpoints",
                buildJsonArray {
                    add(buildJsonObject { put("url", "ws://edge1.example:8765"); put("node", "n1") })
                    add(buildJsonObject { put("url", "ws://edge2.example:8765"); put("node", "n2") })
                    add(buildJsonObject { put("url", "wss://edge3.example:8765"); put("node", "n3") })
                },
            )
            put("refresh_after_seconds", 0)
        }
        assertEquals(
            DiscoveredEndpoints(
                others = listOf("ws://edge2.example:8765", "wss://edge3.example:8765"),
                refreshAfterMs = 60_000L,
            ),
            filterDiscoveredEndpoints("ws://edge1.example:8765", wsPayload),
        )
    }

    @Test
    fun buildFailoverEndpointsPutsDiscoveredFirstAndFailedActiveLast() {
        val ordered = buildFailoverEndpoints(
            discovered = listOf("ws://edge2.example:8765", "ws://edge3.example:8765"),
            configured = listOf("ws://edge1.example:8765", "ws://edge3.example:8765"),
            cursor = 0,
            activeUrl = "ws://edge1.example:8765",
        )
        assertEquals(
            listOf("ws://edge2.example:8765", "ws://edge3.example:8765", "ws://edge1.example:8765"),
            ordered,
        )
    }

    @Test
    fun clientAutomaticallyFailsOverToDiscoveredEndpoint() = runBlocking {
        withTimeout(10_000) {
            val urlA = "ws://edge-a.invalid:8765"
            val urlB = "ws://edge-b.invalid:8765"
            val executor = Executors.newSingleThreadExecutor()

            class FakeEdge(val peers: () -> JsonArray) {
                @Volatile var down = false
                val sockets = CopyOnWriteArrayList<Pair<WebSocket, WebSocketListener>>()

                fun dropAll() {
                    down = true
                    for ((ws, listener) in sockets) {
                        executor.execute { listener.onFailure(ws, IOException("edge stopped"), null) }
                    }
                    sockets.clear()
                }
            }

            val edgeA = FakeEdge {
                buildJsonArray {
                    add(buildJsonObject { put("url", urlA); put("node", "na") })
                    add(buildJsonObject { put("url", urlB); put("node", "nb") })
                }
            }
            val edgeB = FakeEdge {
                buildJsonArray {
                    add(buildJsonObject { put("url", urlB); put("node", "nb") })
                }
            }

            val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
            val httpClient = OkHttpClient()
            val options = ClientOptions(
                credentials = null,
                maxFrameSize = DEFAULT_MAX_FRAME_SIZE,
                handshakeTimeoutMs = 5_000L,
                deadlineGraceMs = null,
                pingIntervalMs = null,
                pingTimeoutMs = DEFAULT_PING_TIMEOUT_MS,
                reconnect = ReconnectPolicy(initialDelayMs = 10L, maxDelayMs = 50L),
                retry = RetryPolicy.DEFAULT,
                interceptors = emptyList(),
                e2eKey = null,
                e2eIdentity = null,
                httpClient = httpClient,
            )

            val client = MeshCallClient(
                listOf(urlA),
                "test-peer",
                options,
                scope,
            ) { ep, request, listener ->
                val edge = if (ep == urlA) edgeA else edgeB
                val ws = object : WebSocket {
                    override fun request(): Request = request
                    override fun queueSize(): Long = 0L
                    override fun send(bytes: ByteString): Boolean = send(bytes.utf8())
                    override fun send(text: String): Boolean {
                        val frame = decodeFrame(text)
                        executor.execute {
                            when (frame) {
                                is Frame.Hello -> listener.onMessage(
                                    this,
                                    Frame.HelloAck(PROTOCOL_VERSION, "c1").encode(),
                                )
                                is Frame.Ping -> listener.onMessage(
                                    this,
                                    Frame.Pong(frame.nonce).encode(),
                                )
                                is Frame.CallOpen -> {
                                    val payload = if (frame.service == ENDPOINTS_SERVICE && frame.method == "list") {
                                        buildJsonObject {
                                            put("endpoints", edge.peers())
                                            put("refresh_after_seconds", 60)
                                        }
                                    } else {
                                        buildJsonObject { put("ok", true) }
                                    }
                                    listener.onMessage(this, Frame.CallResult(frame.callId, payload).encode())
                                }
                                else -> {}
                            }
                        }
                        return true
                    }

                    override fun close(code: Int, reason: String?): Boolean {
                        executor.execute { listener.onClosed(this, code, reason ?: "") }
                        return true
                    }

                    override fun cancel() {
                        executor.execute { listener.onFailure(this, IOException("cancelled"), null) }
                    }
                }
                executor.execute {
                    if (edge.down) {
                        listener.onFailure(ws, IOException("edge down"), null)
                    } else {
                        edge.sockets.add(ws to listener)
                        val response = Response.Builder()
                            .request(request)
                            .protocol(Protocol.HTTP_1_1)
                            .code(101)
                            .message("Switching Protocols")
                            .build()
                        listener.onOpen(ws, response)
                    }
                }
                ws
            }

            try {
                val first = client.unary("demo.v1.Echo", "ping", JsonObject(emptyMap()), CallOptions.DEFAULT)
                assertTrue(first.jsonObject["ok"]!!.jsonPrimitive.boolean)

                val deadline = System.currentTimeMillis() + 2_000L
                while (client.discoveredEndpoints != listOf(urlB) && System.currentTimeMillis() < deadline) {
                    delay(10)
                }
                assertEquals(listOf(urlB), client.discoveredEndpoints)

                edgeA.dropAll()
                delay(50)

                val second = client.unary("demo.v1.Echo", "ping", JsonObject(emptyMap()), CallOptions.DEFAULT)
                assertTrue(second.jsonObject["ok"]!!.jsonPrimitive.boolean)
                assertEquals(urlB, client.endpoint)
            } finally {
                client.close()
                scope.cancel()
                executor.shutdownNow()
            }
        }
    }
}
