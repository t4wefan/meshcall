package io.github.t4wefan.meshcall

import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Job
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Deferred
import kotlinx.coroutines.async
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.emitAll
import kotlinx.coroutines.flow.flow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import java.util.UUID
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicLong
import java.util.concurrent.atomic.AtomicReference

internal class ClientOptions(
    val credentials: RouterCredentials?,
    val maxFrameSize: Int,
    val handshakeTimeoutMs: Long,
    val deadlineGraceMs: Long?,
    val pingIntervalMs: Long?,
    val pingTimeoutMs: Long,
    val reconnect: ReconnectPolicy,
    val retry: RetryPolicy,
    val interceptors: List<ClientInterceptor>,
    val e2eKey: String?,
    val e2eIdentity: E2EIdentity?,
    val httpClient: OkHttpClient,
)

/** One established connection and, on an end-to-end tunnel, its session. */
internal class Link(val connection: Connection, val endpoint: String) {
    @Volatile var e2e: E2ESession? = null
    @Volatile var ready = false
    @Volatile var endpointsJob: Job? = null

    /** Set before the link's calls are failed, so a call registered meanwhile sees it. */
    @Volatile var lost: MeshCallException? = null
}

private fun nowMs(): Long = System.nanoTime() / 1_000_000

internal fun newCallId(): String = UUID.randomUUID().toString().replace("-", "")

internal fun asMeshCallException(error: Throwable): Throwable = when (error) {
    is MeshCallException, is CancellationException, is IllegalArgumentException -> error
    else -> UnavailableException("Could not send: ${error.message}", retryable = true)
}

/**
 * The WebSocket client runtime under [Mesh]: one multiplexed connection,
 * reconnected lazily with backoff after a loss, shared by every call.
 */
internal class MeshCallClient(
    private val endpoints: List<String>,
    private val peerId: String,
    private val options: ClientOptions,
    val scope: CoroutineScope,
    private val socketFactory: ((String, Request, WebSocketListener) -> WebSocket)? = null,
) {
    private val lock = Any()
    @Volatile private var current: Link? = null
    private var connecting: Deferred<Link>? = null
    @Volatile private var everConnected = false

    // Set once the instance confirmed this client's pairing: every later
    // handshake (a reconnect) uses IK with the same key, never the pairing again.
    @Volatile private var paired = false

    // The Router's 4401 answer (revoked or expired credentials): later calls
    // fail with it, reason included, instead of reconnecting.
    @Volatile private var refused: UnauthenticatedException? = null
    @Volatile private var closed = false
    private val calls = ConcurrentHashMap<String, ActiveCall>()
    private val internalCalls = ConcurrentHashMap<String, Pair<Link, CompletableDeferred<Frame>>>()

    /** Index of the endpoint in use (or to try first); advances on failure. */
    @Volatile private var cursor = 0
    @Volatile private var activeEndpoint: String? = null
    @Volatile private var discoveredOther: List<String> = emptyList()

    init {
        require(endpoints.isNotEmpty()) { "At least one endpoint is required" }
    }

    val endpoint: String get() = activeEndpoint ?: endpoints[cursor % endpoints.size]
    internal val discoveredEndpoints: List<String> get() = discoveredOther

    // --- connecting ---------------------------------------------------------------------

    /**
     * Connects if not connected. After a loss this retries with backoff per the
     * reconnect policy; concurrent callers share one attempt sequence.
     */
    suspend fun connect(): Link {
        current?.takeIf { it.connection.isOpen }?.let { return it }
        val attempt = synchronized(lock) {
            current?.takeIf { it.connection.isOpen }?.let { return it }
            closed = false
            connecting ?: scope.async { openWithRetry() }.also { started ->
                connecting = started
                started.invokeOnCompletion { synchronized(lock) { if (connecting === started) connecting = null } }
            }
        }
        return try {
            attempt.await()
        } catch (cancelled: CancellationException) {
            // The caller itself was cancelled: let that through.
            currentCoroutineContext().ensureActive()
            // close() cancelled the shared attempt: fail like the calls it ended.
            throw UnavailableException("Client is closed")
        }
    }

    /** Pings over the current connection; false when there is none or it did not answer in time. */
    suspend fun checkConnection(timeoutMs: Long): Boolean {
        val link = current?.takeIf { it.connection.isOpen } ?: return false
        return link.connection.probe(minOf(timeoutMs, options.pingTimeoutMs))
    }

    private suspend fun openWithRetry(): Link {
        refused?.let { throw it }
        val retry = options.reconnect.enabled && everConnected
        val delays = if (retry) options.reconnect.delays() else null
        while (true) {
            try {
                val link = openAnyEndpoint()
                everConnected = true
                return link
            } catch (error: CancellationException) {
                throw error
            } catch (error: Throwable) {
                // Refused credentials fail the same way again: report them at once.
                if (error is UnauthenticatedException || error is PermissionDeniedException) throw error
                val failure = error as? MeshCallException
                    ?: UnavailableException("Could not connect: ${error.message}", retryable = true)
                if (delays == null || !delays.hasNext() || closed) throw failure
                delay(delays.next())
            }
        }
    }

    /** One pass over candidate endpoints: discovered alternate edges first after a loss. */
    private suspend fun openAnyEndpoint(): Link {
        val discovered = discoveredOther
        val candidates = if (everConnected && discovered.isNotEmpty()) {
            buildFailoverEndpoints(discovered, endpoints, cursor, activeEndpoint)
        } else {
            List(endpoints.size) { offset -> endpoints[(cursor + offset) % endpoints.size] }
        }
        var last: Throwable? = null
        for (ep in candidates) {
            try {
                val link = open(ep)
                activeEndpoint = ep
                val idx = endpoints.indexOf(ep)
                if (idx >= 0) cursor = idx
                return link
            } catch (error: CancellationException) {
                throw error
            } catch (error: Throwable) {
                last = error
            }
        }
        throw last ?: UnavailableException("No endpoint", retryable = true)
    }

    private suspend fun open(endpoint: String): Link {
        val ready = CompletableDeferred<Link>()
        val handshake = arrayOfNulls<ClientHandshake>(1)
        var handshakeId: String? = null
        // A pairing: the confirmation call and the session it confirms.
        val confirmId = AtomicReference<String?>(null)
        var pairingSession: E2ESession? = null
        // Covers the WebSocket, hello and handshake; a pairing confirmation gets longer.
        val deadline = AtomicLong(nowMs() + options.handshakeTimeoutMs)
        lateinit var link: Link

        fun fail(error: Throwable) {
            if (ready.completeExceptionally(error)) {
                link.connection.close(error as? MeshCallException ?: connectionLost(error.message))
                link.connection.closeSocket(1000, null)
            }
        }

        fun becomeReady(session: E2ESession?) {
            link.e2e = session
            link.ready = true
            synchronized(lock) { current = link }
            link.connection.startKeepalive()
            startEndpointsRefresh(link)
            ready.complete(link)
        }

        val connection = Connection(
            scope, options.maxFrameSize, options.pingIntervalMs, options.pingTimeoutMs,
            object : Connection.Events {
                override fun onOpen(connection: Connection) {
                    connection.enqueue(Frame.Hello(PROTOCOL_VERSION, "client", peerId)).invokeOnCompletion { error ->
                        if (error != null) fail(error)
                    }
                }

                override fun onFrame(connection: Connection, frame: Frame) {
                    if (link.ready) {
                        route(link, frame)
                        return
                    }
                    try {
                        val id = handshakeId
                        if (id != null) {
                            // After hello.ack on an E2E tunnel: the instance must answer the
                            // handshake towards the pinned key before any call is made.
                            if (frame !is Frame.CallResult && frame !is Frame.CallError) return
                            val started = handshake[0]!!
                            val confirming = confirmId.get()
                            if (confirming != null) {
                                if (frame.callId != confirming) return
                                started.confirmed(frame)
                                // The instance accepted this key: IK from now on, reconnects included.
                                paired = true
                                becomeReady(pairingSession)
                                return
                            }
                            if (frame.callId != id) return
                            val session = started.finish(frame)
                            if (!started.confirms) {
                                becomeReady(session)
                                return
                            }
                            // Pairing: prove the PSK before the first call. The instance may
                            // wait for a person to accept the client.
                            val callId = newCallId()
                            confirmId.set(callId)
                            pairingSession = session
                            deadline.set(nowMs() + E2E_CONFIRM_TIMEOUT_MS + clientDeadlineGraceMs(E2E_CONFIRM_TIMEOUT_MS))
                            connection.enqueue(started.confirmFrame(callId, session))
                                .invokeOnCompletion { error -> if (error != null) fail(error) }
                            return
                        }
                        if (frame !is Frame.HelloAck || frame.protocol != PROTOCOL_VERSION) {
                            throw ProtocolErrorException("Expected compatible hello.ack")
                        }
                        val e2eKey = options.e2eKey
                        if (e2eKey == null) {
                            becomeReady(null)
                            return
                        }
                        val callId = newCallId()
                        handshakeId = callId
                        val started = ClientHandshake(
                            e2eKey, callId, options.credentials?.token ?: "", options.e2eIdentity, paired,
                        )
                        handshake[0] = started
                        connection.enqueue(started.frame).invokeOnCompletion { error -> if (error != null) fail(error) }
                    } catch (error: Throwable) {
                        fail(error)
                    }
                }

                override fun onBadFrame(connection: Connection, error: FrameDecodeException) {
                    if (!link.ready) {
                        fail(ProtocolErrorException(error.message ?: "Invalid MeshCall frame"))
                        return
                    }
                    badFrame(link, error)
                }

                override fun onGone(connection: Connection, error: MeshCallException, upgradeRefused: Boolean) {
                    if (!link.ready) {
                        val wrapped = if (handshakeId != null && error.reason != "e2e_handshake_failed" && error.reason != "pairing_unknown") {
                            MeshCallException.fromCode(
                                error.code,
                                error.message ?: "",
                                retryable = error.retryable,
                                details = error.details.plus("stage", JsonPrimitive("e2e_handshake")),
                            )
                        } else {
                            error
                        }
                        fail(wrapped)
                        return
                    }
                    if (error is UnauthenticatedException) refused = error
                    // Start the next connect from the following endpoint: the one
                    // that just died is the least likely to come back first.
                    if (current === link && endpoints.size > 1) cursor = (cursor + 1) % endpoints.size
                    // Whether or not a newer link replaced it, its calls end here.
                    detach(link, error)
                }
            },
        )
        link = Link(connection, endpoint)
        val request = try {
            Request.Builder().url(endpoint).apply {
                options.credentials?.let { header("Authorization", it.authorization) }
            }.build()
        } catch (error: IllegalArgumentException) {
            throw IllegalArgumentException("Invalid Router endpoint $endpoint: ${error.message}")
        }
        // TimeUnit, not java.time: Android has java.time only from API 26.
        val client = options.httpClient.newBuilder()
            .connectTimeout(options.handshakeTimeoutMs, TimeUnit.MILLISECONDS)
            .pingInterval(0, TimeUnit.MILLISECONDS) // keepalive is protocol-level ping/pong
            .readTimeout(0, TimeUnit.MILLISECONDS)
            .build()
        connection.attach(socketFactory?.invoke(endpoint, request, connection) ?: client.newWebSocket(request, connection))
        try {
            while (true) {
                val left = deadline.get() - nowMs()
                if (left > 0) {
                    withTimeoutOrNull(left) { ready.await() }?.let { return it }
                    continue // the deadline may have moved on meanwhile
                }
                val error = if (confirmId.get() != null) {
                    DeadlineExceededException(
                        "End-to-end pairing confirmation timed out",
                        details = details("source" to "client", "stage" to "e2e_handshake"),
                    )
                } else if (handshakeId != null) {
                    DeadlineExceededException(
                        "End-to-end handshake timed out",
                        details = details("source" to "client", "stage" to "e2e_handshake"),
                    )
                } else {
                    DeadlineExceededException("MeshCall handshake timed out")
                }
                fail(error)
                // Throws [error], unless the link became ready just as time ran out.
                return ready.await()
            }
        } catch (error: CancellationException) {
            fail(error)
            throw error
        }
    }

    // --- incoming frames ---------------------------------------------------------------

    private fun route(link: Link, frame: Frame) {
        val callId = frame.callId ?: return
        if (frame is Frame.CallResult || frame is Frame.CallError) {
            val internal = internalCalls[callId]
            if (internal != null && internal.first === link) {
                internalCalls.remove(callId, internal)
                internal.second.complete(frame)
                return
            }
        }
        val call = calls[callId] ?: return
        if (call.link !== link) return
        var opened = frame
        val sealed = call.sealed
        if (link.e2e != null && sealed != null) {
            opened = try {
                sealed.open(frame)
            } catch (error: Exception) {
                // A frame the instance did not seal: not from the other end. The
                // session stays; only this call ends.
                call.abort(
                    UnauthenticatedException(
                        "Sealed frame rejected: ${error.message}",
                        details = details("source" to "client", "reason" to "e2e_frame_rejected"),
                    ),
                    "e2e_frame_rejected",
                )
                return
            }
        }
        val sessionLost = sealed != null && opened is Frame.CallError &&
            (opened.error.details?.get("reason") as? JsonPrimitive)?.content == "e2e_session_unknown"
        if (sessionLost) {
            // The instance lost the session: whatever the call shape, the next
            // call handshakes again on a new connection. Stop handing this one
            // out before the caller sees the error, or a retry could start on it
            // and fail with the reset below.
            synchronized(lock) { if (current === link) current = null }
        }
        call.receive(opened)
        if (sessionLost) resetConnection(link)
    }

    private fun badFrame(link: Link, error: FrameDecodeException) {
        // A malformed frame that still names a call fails only that call.
        val call = error.callId?.let { calls[it] }
        if (call != null && call.link === link) {
            call.fail(ProtocolErrorException(error.message ?: "Invalid MeshCall frame"))
            return
        }
        val failure = ProtocolErrorException(error.message ?: "Invalid MeshCall frame")
        detach(link, failure)
        link.connection.closeSocket(1002, "Invalid MeshCall frame")
    }

    private fun detach(link: Link, error: MeshCallException) {
        synchronized(lock) {
            if (current === link) current = null
        }
        link.lost = error
        link.endpointsJob?.cancel()
        link.connection.close(error)
        for (call in calls.values) {
            if (call.link === link) call.fail(error)
        }
        val iterator = internalCalls.entries.iterator()
        while (iterator.hasNext()) {
            val entry = iterator.next()
            if (entry.value.first === link) {
                iterator.remove()
                entry.value.second.completeExceptionally(error)
            }
        }
    }

    private fun startEndpointsRefresh(link: Link) {
        if (!isWebSocketUrl(link.endpoint)) return
        link.endpointsJob?.cancel()
        link.endpointsJob = scope.launch { refreshEndpointsLoop(link) }
    }

    private suspend fun refreshEndpointsLoop(link: Link) {
        while (currentCoroutineContext().isActive && current === link && !closed && link.lost == null) {
            val frame = try {
                callInternal(link, ENDPOINTS_SERVICE, "list", JsonObject(emptyMap()))
            } catch (_: Throwable) {
                return
            }
            if (current !== link || closed || link.lost != null) return
            val waitMs = when (frame) {
                is Frame.CallError -> {
                    if (frame.error.code == ErrorCode.METHOD_NOT_FOUND) return
                    5_000L
                }
                is Frame.CallResult -> {
                    val filtered = filterDiscoveredEndpoints(link.endpoint, frame.payload)
                    if (filtered != null) {
                        discoveredOther = filtered.others
                        filtered.refreshAfterMs
                    } else {
                        60_000L
                    }
                }
                else -> 60_000L
            }
            delay(waitMs)
        }
    }

    private suspend fun callInternal(link: Link, service: String, method: String, payload: JsonElement): Frame {
        if (current !== link || link.lost != null) {
            throw UnavailableException("Client is not connected", retryable = true)
        }
        val callId = newCallId()
        val response = CompletableDeferred<Frame>()
        val entry = link to response
        internalCalls[callId] = entry
        try {
            link.connection.enqueue(
                Frame.CallOpen(
                    callId = callId,
                    service = service,
                    method = method,
                    payload = payload,
                    timeoutMs = 5_000L,
                ),
            ).invokeOnCompletion { error ->
                if (error != null) response.completeExceptionally(error)
            }
            return withTimeoutOrNull(5_000L) { response.await() }
                ?: throw DeadlineExceededException("Endpoints request timed out")
        } finally {
            internalCalls.remove(callId, entry)
        }
    }

    /** Drops [link] (its end-to-end session is stale); the next call reconnects. */
    private fun resetConnection(link: Link) {
        detach(link, UnavailableException("End-to-end session reset", retryable = true))
        link.connection.closeSocket(1000, "e2e session reset")
    }

    internal fun forget(call: ActiveCall) {
        calls.remove(call.callId, call)
    }

    /** Seals (on an E2E link) and queues a frame of [call]. */
    internal fun enqueue(call: ActiveCall, frame: Frame): CompletableDeferred<Unit> {
        val link = call.link
        val out = if (link.e2e != null) {
            val sealed = call.sealed
            if (sealed == null && (frame is Frame.StreamItem ||
                    (frame is Frame.CallOpen && !frame.service.startsWith(ROUTER_SERVICE_PREFIX)))
            ) {
                return CompletableDeferred<Unit>().also { it.completeExceptionally(CallCancelledException("Call is closed")) }
            }
            sealed?.seal(frame) ?: frame
        } else {
            frame
        }
        return link.connection.enqueue(out)
    }

    // --- calls ---------------------------------------------------------------------------

    /** Milliseconds left in the client-side budget, which started before connecting. */
    private fun localBudgetMs(options: CallOptions, startedAt: Long): Long? {
        val timeout = options.timeoutMs ?: return null
        val grace = this.options.deadlineGraceMs ?: clientDeadlineGraceMs(timeout)
        return maxOf(0, timeout + grace - (nowMs() - startedAt))
    }

    /** [connect] bounded by the caller's local budget. */
    private suspend fun connectWithin(options: CallOptions, startedAt: Long): Link {
        val budget = localBudgetMs(options, startedAt) ?: return connect()
        return withTimeoutOrNull(budget) { connect() } ?: throw localDeadlineError()
    }

    private fun register(link: Link, info: ClientCallInfo, startedAt: Long): ActiveCall {
        // Every frame of a call opened on an E2E connection is sealed under its session.
        // The Router answers its own services itself: those calls stay clear.
        val session = link.e2e
        val sealed = if (session != null && !info.service.startsWith(ROUTER_SERVICE_PREFIX)) {
            SealedCall(session, info.service, info.method)
        } else {
            null
        }
        val call = ActiveCall(this, link, newCallId(), info.service, info.method, info.stream, sealed, info)
        calls[call.callId] = call
        call.armDeadline(localBudgetMs(info.options, startedAt))
        link.lost?.let { call.fail(it) }
        return call
    }

    private fun openFrame(call: ActiveCall, request: JsonElement, options: CallOptions): Frame.CallOpen = Frame.CallOpen(
        callId = call.callId,
        service = call.service,
        method = call.method,
        payload = request,
        timeoutMs = options.timeoutMs?.coerceAtLeast(1),
        idleTimeoutMs = options.idleTimeoutMs?.coerceAtLeast(1),
        metadata = validateMetadata(options.metadata),
        idempotencyKey = options.idempotencyKey,
        instanceId = options.instance,
    )

    /** Sends `call.open`; a failure to send fails the call instead of throwing. */
    private suspend fun sendOpen(call: ActiveCall, request: JsonElement, options: CallOptions) {
        try {
            enqueue(call, openFrame(call, request, options)).await()
        } catch (error: CancellationException) {
            call.cancel("caller_cancelled")
            throw error
        } catch (error: Throwable) {
            call.fail(asMeshCallException(error))
        }
    }

    /** Awaits the terminal frame; a caller that gives up cancels the call. */
    private suspend fun awaitResult(call: ActiveCall, info: ClientCallInfo): JsonElement {
        try {
            return call.result.await().payload ?: JsonNull
        } catch (error: CancellationException) {
            call.cancel("caller_cancelled")
            throw error
        } finally {
            info.trailers = call.trailers
        }
    }

    suspend fun unary(service: String, method: String, request: JsonElement, options: CallOptions): JsonElement {
        options.validate()
        val info = ClientCallInfo(service, method, StreamShape.UNARY, options)
        return runChain(info) { attemptInfo ->
            try {
                unaryAttempt(attemptInfo, request)
            } catch (error: UnauthenticatedException) {
                if (error.reason != "e2e_session_unknown") throw error
                // The instance lost the session (it reconnected): the call never ran.
                // route() has already dropped the connection the error came on (and
                // only that one: a concurrent call may have replaced it); handshake
                // again on a new connection and retry once.
                unaryAttempt(attemptInfo, request)
            }
        } as JsonElement
    }

    private suspend fun unaryAttempt(info: ClientCallInfo, request: JsonElement): JsonElement {
        currentCoroutineContext().ensureActive()
        val startedAt = nowMs()
        val link = connectWithin(info.options, startedAt)
        val call = register(link, info, startedAt)
        sendOpen(call, request, info.options)
        return awaitResult(call, info)
    }

    /**
     * Sends [items] to the server and returns its final result. The server
     * grants input credit with `stream.window` frames.
     */
    suspend fun clientStream(
        service: String,
        method: String,
        request: JsonElement,
        items: Flow<JsonElement>,
        options: CallOptions,
    ): JsonElement {
        options.validate()
        val info = ClientCallInfo(service, method, StreamShape.CLIENT_STREAM, options)
        return runChain(info) { attemptInfo ->
            currentCoroutineContext().ensureActive()
            val startedAt = nowMs()
            val link = connectWithin(attemptInfo.options, startedAt)
            val call = register(link, attemptInfo, startedAt)
            sendOpen(call, request, attemptInfo.options)
            if (call.isTerminal) return@runChain awaitResult(call, attemptInfo)
            // Not a child of the caller: a producer blocked in a Java iterator's
            // next() would otherwise hold the result (and an error or deadline)
            // until its next item. It keeps the caller's dispatcher and context.
            val pump = scope.launch(currentCoroutineContext().minusKey(Job)) { pumpInput(call, items) }
            try {
                awaitResult(call, attemptInfo)
            } finally {
                // The server normally answers after stream.end; if it fails
                // early, the producer stops.
                pump.cancel()
            }
        } as JsonElement
    }

    private suspend fun pumpInput(call: ActiveCall, items: Flow<JsonElement>) {
        try {
            items.collect { item ->
                if (call.isTerminal) throw StopPump
                call.sendInput(item)
            }
            if (!call.isTerminal) call.closeInput()
        } catch (_: StopPump) {
        } catch (error: CancellationException) {
            throw error
        } catch (error: Throwable) {
            if (!call.isTerminal) call.abort(error, "input_producer_failed")
        }
    }

    private object StopPump : CancellationException("call ended") {
        private fun readResolve(): Any = StopPump
    }

    /** A cold flow: each collection opens one server-stream call. */
    fun serverStream(service: String, method: String, request: JsonElement, options: CallOptions): Flow<JsonElement> = flow {
        options.validate()
        val info = ClientCallInfo(service, method, StreamShape.SERVER_STREAM, options)
        val call = runChain(info) { openStream(it, request) } as? ActiveCall
            ?: throw IllegalStateException("Client interceptors must return the stream produced by next")
        emitAll(call.outputFlow())
    }

    /**
     * Opens a duplex call (docs/protocol.md → Duplex calls). Never retried; an
     * idempotency key is refused by the Router.
     */
    suspend fun duplex(service: String, method: String, request: JsonElement, options: CallOptions): ActiveCall {
        options.validate()
        val info = ClientCallInfo(service, method, StreamShape.DUPLEX, options)
        return runChain(info) { openStream(it, request) } as? ActiveCall
            ?: throw IllegalStateException("Client interceptors must return the call produced by next")
    }

    private suspend fun openStream(info: ClientCallInfo, request: JsonElement): ActiveCall {
        currentCoroutineContext().ensureActive()
        val startedAt = nowMs()
        val link = connectWithin(info.options, startedAt)
        val call = register(link, info, startedAt)
        try {
            enqueue(call, openFrame(call, request, info.options)).await()
            call.grantOutput(INITIAL_STREAM_CREDIT)
            enqueue(call, Frame.StreamWindow(call.callId, Direction.SERVER, INITIAL_STREAM_CREDIT)).await()
            call.armIdle(info.options.idleTimeoutMs)
            return call
        } catch (error: CancellationException) {
            call.cancel("caller_cancelled")
            throw error
        } catch (error: Throwable) {
            val failure = asMeshCallException(error)
            call.fail(failure)
            throw failure
        }
    }

    /**
     * Invokes the interceptor chain; the first interceptor is outermost. The
     * built-in retry policy wraps everything so user interceptors see each
     * attempt.
     */
    private suspend fun runChain(info: ClientCallInfo, innermost: suspend (ClientCallInfo) -> Any?): Any? {
        var next = ClientCallNext { innermost(it) }
        for (interceptor in options.interceptors.asReversed()) {
            val inner = next
            next = ClientCallNext { interceptor.intercept(it, inner) }
        }
        val policy = options.retry
        if (policy.enabled && info.stream == StreamShape.UNARY) {
            val inner = next
            next = ClientCallNext { retryCall(policy, it, inner) }
        }
        return next.proceed(info)
    }

    fun close() {
        val link = synchronized(lock) {
            closed = true
            connecting?.cancel()
            connecting = null
            current.also { current = null }
        }
        val error = UnavailableException("Client is closed")
        if (link != null) {
            detach(link, error)
            link.connection.closeSocket(1000, null)
        }
        for (call in calls.values) call.fail(error)
        val iterator = internalCalls.entries.iterator()
        while (iterator.hasNext()) {
            val entry = iterator.next()
            iterator.remove()
            entry.value.second.completeExceptionally(error)
        }
    }
}

private suspend fun retryCall(policy: RetryPolicy, info: ClientCallInfo, next: ClientCallNext): Any? {
    val mayRetry = info.options.idempotent || info.options.idempotencyKey != null
    val deadline = info.options.timeoutMs?.let { nowMs() + it }
    var attempt = 1
    while (true) {
        try {
            return next.proceed(info)
        } catch (error: MeshCallException) {
            fun give(): Nothing {
                if (attempt > 1) {
                    throw MeshCallException.fromCode(
                        error.code, error.message ?: "", error.retryable, error.details.plus("attempts", JsonPrimitive(attempt)),
                    )
                }
                throw error
            }
            if (!mayRetry || !error.retryable || error.code !in policy.retryCodes || attempt >= policy.maxAttempts) give()
            val wait = policy.delayMs(attempt)
            if (deadline != null) {
                val remaining = deadline - nowMs()
                if (remaining <= wait) give()
                info.options = info.options.withTimeoutMs(remaining - wait)
            }
            delay(wait)
            attempt += 1
        }
    }
}
