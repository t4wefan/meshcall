#if os(macOS)
    import Foundation
    import XCTest

    @testable import MeshCall

    // The client half of conformance/tunnel.go and conformance/e2e.go.
    final class TunnelTests: LiveTestCase {
        private func open(
            _ services: [String] = [fixture], principal: String = "user:alice/device:phone", e2e: Bool = false
        ) async throws -> TunnelGrant {
            let opened = try await mesh.tunnels.open(
                OpenTunnelRequest(
                    instance: LiveMesh.instance, scopes: services.map { TunnelScope(service: $0) },
                    principal: principal, ttlSeconds: 600, e2eKey: e2e ? live.e2eKey : nil))
            return opened.grant(routerURL: live.routerURL)
        }

        // conformance-scenario: tunnel.scope
        func testATunnelReachesOnlyItsInstanceAndCarriesItsIdentity() async throws {
            let grant = try await open()
            XCTAssertTrue(grant.credential.hasPrefix("mtun_"))
            XCTAssertNil(grant.e2eKey)
            let tunnel = try Mesh(tunnel: grant)
            defer { Task { await tunnel.close() } }

            let echo = try await tunnel.unary(fixture, "echo", Echo(value: 5, text: "through"), as: Echo.self)
            XCTAssertEqual(echo.value, 5)
            let seen = try await tunnel.unary(fixture, "tunnel_info", Empty(), as: TunnelSeen.self)
            XCTAssertEqual(seen.tunnel_id, grant.tunnelID)
            XCTAssertEqual(seen.principal, "user:alice/device:phone")
            XCTAssertFalse(seen.sealed)

            var count = 0
            for try await _ in try await tunnel.serverStream(fixture, "count", Count(n: 20), of: Index.self) { count += 1 }
            XCTAssertEqual(count, 20)

            let outside = await meshError {
                _ = try await tunnel.unary(targeted, "whoami", Empty(), as: WhoAmI.self)
            }
            XCTAssertEqual(outside?.code, .permissionDenied)
            XCTAssertEqual(outside?.reason, "tunnel_scope")

            let identity = try await tunnel.auth.whoami()
            XCTAssertEqual(identity.tunnel?.tunnelID, grant.tunnelID)
        }

        // conformance-scenario: e2e.all_shapes
        func testEveryShapeIsSealedEndToEnd() async throws {
            let grant = try await open([fixture, vault], e2e: true)
            XCTAssertTrue(grant.credential.hasPrefix("mtun_e2e."))
            XCTAssertEqual(grant.e2eKey, live.e2eKey)
            let tunnel = try Mesh(tunnel: grant)
            defer { Task { await tunnel.close() } }

            let echo = try await tunnel.unary(fixture, "echo", Echo(value: 11, text: "sealed 🔒"), as: Echo.self)
            XCTAssertEqual(echo, Echo(value: 11, text: "sealed 🔒"))
            let seen = try await tunnel.unary(fixture, "tunnel_info", Empty(), as: TunnelSeen.self)
            XCTAssertTrue(seen.sealed)
            XCTAssertEqual(seen.principal, "user:alice/device:phone")
            let peek = try await tunnel.unary(vault, "peek", Empty(), as: Peek.self)
            XCTAssertTrue(peek.sealed)

            var indices: [Int] = []
            for try await item in try await tunnel.serverStream(fixture, "count", Count(n: 30), of: Index.self) {
                indices.append(item.index)
            }
            XCTAssertEqual(indices, Array(0..<30))

            let total = try await tunnel.clientStream(
                fixture, "sum", SumRequest(offset: 1), items: items((1...20).map { Value(value: $0) }), as: Total.self)
            XCTAssertEqual(total.total, 211)

            let chat = try await tunnel.duplex(fixture, "chat", ChatRequest(prefix: ">"), input: Text.self, output: Text.self)
            let output = chat.makeAsyncIterator()
            try await chat.send(Text(text: "x"))
            let reply = try await output.next()
            XCTAssertEqual(reply?.text, ">x")
            try await chat.closeSend()
            let done = try await output.next()
            XCTAssertEqual(done?.text, "done:1")

            // Sealed error messages and details open again here.
            let failure = await meshError {
                _ = try await tunnel.unary(
                    fixture, "fail", Fail(code: "app.v1.secret", message: "only for you"), as: Empty.self)
            }
            XCTAssertEqual(failure?.code, ErrorCode("app.v1.secret"))
            XCTAssertEqual(failure?.message, "only for you")
            XCTAssertEqual(failure?.details["from"], "fixture")
        }

        // conformance-scenario: e2e.wrong_key
        func testAWrongPinnedKeyNeverSendsACall() async throws {
            var grant = try await open(e2e: true)
            grant.e2eKey = E2EKeyPair.generate().publicKey
            let tunnel = try Mesh(tunnel: grant)
            defer { Task { await tunnel.close() } }
            let error = await meshError { _ = try await tunnel.unary(fixture, "echo", Echo(value: 1, text: "x"), as: Echo.self) }
            XCTAssertEqual(error?.code, .unauthenticated)
            XCTAssertEqual(error?.reason, "e2e_handshake_failed")
        }

        // conformance-scenario: e2e.handshake_instance_offline
        func testOfflineInstanceDuringHandshakePreservesRetryableUnavailable() async throws {
            let grant = try await open(e2e: true)
            try live.stopFixture()
            defer { try? live.startFixture() }
            let tunnel = try Mesh(tunnel: grant)
            defer { Task { await tunnel.close() } }
            let error = await meshError {
                _ = try await tunnel.unary(fixture, "echo", Echo(value: 1, text: "x"), as: Echo.self)
            }
            XCTAssertEqual(error?.code, .unavailable)
            XCTAssertEqual(error?.retryable, true)
            XCTAssertEqual(error?.reason, "instance_offline")
            XCTAssertEqual(error?.details["stage"]?.stringValue, "e2e_handshake")
            try live.startFixture()
            var ok: Echo?
            for _ in 0..<40 {
                do {
                    ok = try await tunnel.unary(fixture, "echo", Echo(value: 2, text: "back"), as: Echo.self)
                    break
                } catch let err as MeshCallError where err.code == .unavailable && err.reason == "instance_offline" {
                    try await Task.sleep(for: .milliseconds(50))
                }
            }
            XCTAssertEqual(ok?.value, 2)
        }

        // conformance-scenario: e2e.required
        func testAPlainTunnelRequiredToBeSealedIsRefusedAtOpen() async throws {
            let error = await meshError { _ = try await self.open([vault]) }
            XCTAssertEqual(error?.code, .permissionDenied)
            XCTAssertEqual(error?.reason, "tunnel_rejected")
        }

        // conformance-scenario: e2e.agreement
        func testAnEndToEndCredentialWithoutItsKeyIsRefusedBeforeConnecting() async throws {
            var grant = try await open(e2e: true)
            grant.e2eKey = nil
            XCTAssertThrowsError(try Mesh(tunnel: grant)) { XCTAssertTrue($0 is ConfigurationError) }
        }

        // conformance-scenario: e2e.session_lost
        func testAnInstanceThatLostTheSessionGetsANewHandshake() async throws {
            let grant = try await open(e2e: true)
            let tunnel = try Mesh(tunnel: grant)
            defer { Task { await tunnel.close() } }
            _ = try await tunnel.unary(fixture, "echo", Echo(value: 1, text: "first"), as: Echo.self)

            try live.restartFixture()
            // The tunnel resumes; the instance answers e2e_session_unknown, and the
            // client handshakes again on a new connection and retries once.
            let echo = try await tunnel.unary(
                fixture, "echo", Echo(value: 2, text: "second"), as: Echo.self, options: CallOptions(timeout: .seconds(10)))
            XCTAssertEqual(echo.value, 2)
        }

        // conformance-scenario: tunnel.revoked
        func testRevokingEndsCallsAndLaterCallsKeepTheAnswer() async throws {
            let grant = try await open(e2e: true)
            let tunnel = try Mesh(tunnel: grant)
            defer { Task { await tunnel.close() } }
            let stream = try await tunnel.serverStream(fixture, "count", Count(n: 1000, gap_ms: 20), of: Index.self)
            let iterator = stream.makeAsyncIterator()
            _ = try await iterator.next()

            let revoked = try await mesh.tunnels.revoke(grant.tunnelID!)
            XCTAssertTrue(revoked)
            let ended = await meshError { while try await iterator.next() != nil {} }
            XCTAssertEqual(ended?.code, .unauthenticated)
            XCTAssertEqual(ended?.reason, "tunnel_revoked")
            XCTAssertEqual(ended?.source, "router")

            let later = await meshError { _ = try await tunnel.unary(fixture, "echo", Echo(value: 1, text: "x"), as: Echo.self) }
            XCTAssertEqual(later?.code, .unauthenticated)
            XCTAssertEqual(later?.reason, "tunnel_revoked")
        }
    }

    struct PeerSeen: Codable, Sendable {
        var `protocol`: String?
        var peer_key: String?
        var pairing_id: String?
    }

    let paired = "conformance.v1.Paired"
    let ikProtocol = "Noise_IK_25519_AESGCM_SHA256"
    let ikpsk2Protocol = "Noise_IKpsk2_25519_AESGCM_SHA256"

    // The client half of conformance/e2e_peers.go: clients that authenticate
    // themselves end to end (IK) or pair first (IKpsk2). Its own environment:
    // pairings are spent once per fixture.
    final class E2EPeerTests: LiveTestCase {
        private func grant() async throws -> TunnelGrant {
            let opened = try await mesh.tunnels.open(
                OpenTunnelRequest(
                    instance: LiveMesh.instance, scopes: [TunnelScope(service: fixture), TunnelScope(service: paired)],
                    principal: "user:alice/device:phone", ttlSeconds: 600, e2eKey: live.e2eKey))
            return opened.grant(routerURL: live.routerURL)
        }

        private func client(_ privateKey: String, pairing: E2EPairing? = nil) async throws -> Mesh {
            let grant = try await grant()
            return try Mesh(
                tunnel: grant, identity: E2EIdentity(privateKey: privateKey, instanceID: grant.instanceID, pairing: pairing))
        }

        private func peer(_ mesh: Mesh) async throws -> PeerSeen {
            try await mesh.unary(paired, "peer", Empty(), as: PeerSeen.self, options: CallOptions(timeout: .seconds(10)))
        }

        private func pairing(_ index: Int) throws -> E2EPairing {
            guard live.e2ePairings.count > index else {
                throw XCTSkip("meshcall-conformance env gave no e2e_pairings (rebuild meshcall-router/bin)")
            }
            return live.e2ePairings[index]
        }

        // conformance-scenario: e2e.ik
        func testAKnownClientKeyReachesThePairedService() async throws {
            let key = live.e2eClientKey
            let tunnel = try await client(key)
            defer { Task { await tunnel.close() } }
            let seen = try await peer(tunnel)
            XCTAssertEqual(seen.protocol, ikProtocol)
            XCTAssertEqual(seen.peer_key, try E2EKeyPair.publicKey(of: key))
            XCTAssertNil(seen.pairing_id)
            let echo = try await tunnel.unary(fixture, "echo", Echo(value: 3, text: "known"), as: Echo.self)
            XCTAssertEqual(echo.value, 3)
        }

        // conformance-scenario: e2e.ik_unknown_key
        func testAnUnknownClientKeyFailsTheHandshakeOnce() async throws {
            let tunnel = try await client(E2EKeyPair.generate().privateKey)
            defer { Task { await tunnel.close() } }
            let error = await meshError {
                _ = try await tunnel.unary(
                    fixture, "echo", Echo(value: 1, text: "x"), as: Echo.self,
                    options: CallOptions(timeout: .seconds(10), idempotent: true))
            }
            XCTAssertEqual(error?.code, .unauthenticated)
            XCTAssertEqual(error?.reason, "e2e_handshake_failed")
            XCTAssertEqual(error?.retryable, false)
            XCTAssertNil(error?.details["attempts"], "not retried")
        }

        // conformance-scenario: e2e.peer_required
        func testAClientWithoutAKeyIsRefusedByThePairedService() async throws {
            let tunnel = try Mesh(tunnel: try await grant())  // NK
            defer { Task { await tunnel.close() } }
            let error = await meshError { _ = try await self.peer(tunnel) }
            XCTAssertEqual(error?.code, .permissionDenied)
            XCTAssertEqual(error?.reason, "e2e_peer_required")
            let echo = try await tunnel.unary(fixture, "echo", Echo(value: 2, text: "nk"), as: Echo.self)
            XCTAssertEqual(echo.value, 2)
        }

        // conformance-scenario: e2e.pairing
        func testPairingThenTheKeyIsKnown() async throws {
            let pairing = try pairing(0)
            let key = E2EKeyPair.generate()
            let pairingClient = try await client(key.privateKey, pairing: pairing)
            defer { Task { await pairingClient.close() } }
            let seen = try await peer(pairingClient)
            XCTAssertEqual(seen.protocol, ikpsk2Protocol)
            XCTAssertEqual(seen.peer_key, key.publicKey)
            XCTAssertEqual(seen.pairing_id, pairing.id)

            // The pairing is spent: another key cannot use it.
            let intruder = try await client(E2EKeyPair.generate().privateKey, pairing: pairing)
            defer { Task { await intruder.close() } }
            let refused = await meshError { _ = try await self.peer(intruder) }
            XCTAssertEqual(refused?.code, .unauthenticated)
            XCTAssertEqual(refused?.reason, "e2e_handshake_failed")

            // The paired key is known now: a new client with no pairing uses IK.
            let known = try await client(key.privateKey)
            defer { Task { await known.close() } }
            let again = try await peer(known)
            XCTAssertEqual(again.protocol, ikProtocol)
            XCTAssertEqual(again.peer_key, key.publicKey)
            XCTAssertNil(again.pairing_id)
        }

        // conformance-scenario: e2e.pairing_wrong_psk
        func testAWrongPSKDoesNotSpendThePairing() async throws {
            let pairing = try pairing(1)
            let key = E2EKeyPair.generate()
            let wrong = try await client(
                key.privateKey, pairing: E2EPairing(id: pairing.id, psk: base64URLEncode(Data(repeating: 9, count: 32))))
            defer { Task { await wrong.close() } }
            let error = await meshError { _ = try await self.peer(wrong) }
            XCTAssertEqual(error?.code, .unauthenticated)
            XCTAssertEqual(error?.reason, "e2e_handshake_failed")

            let right = try await client(key.privateKey, pairing: pairing)
            defer { Task { await right.close() } }
            let seen = try await peer(right)
            XCTAssertEqual(seen.protocol, ikpsk2Protocol)
            XCTAssertEqual(seen.pairing_id, pairing.id)
        }

        // conformance-scenario: e2e.pairing_reconnect
        func testAfterAConfirmedPairingAReconnectUsesIK() async throws {
            let pairing = try pairing(2)
            let key = E2EKeyPair.generate()
            let tunnel = try await client(key.privateKey, pairing: pairing)
            defer { Task { await tunnel.close() } }
            let first = try await peer(tunnel)
            XCTAssertEqual(first.protocol, ikpsk2Protocol)

            live.pauseRouter()
            let alive = await tunnel.checkConnection(timeout: .milliseconds(300))
            live.resumeRouter()
            XCTAssertFalse(alive)

            // The pairing is spent; the same Mesh handshakes again with IK.
            let second = try await peer(tunnel)
            XCTAssertEqual(second.protocol, ikProtocol)
            XCTAssertEqual(second.peer_key, key.publicKey)
            XCTAssertNil(second.pairing_id)
        }
    }

    // Connection loss, reconnect and the foreground check, against Routers
    // that stop and restart under the client.
    final class ReconnectTests: LiveTestCase {
        // conformance-scenario: reconnect.router_restart
        func testCallsAfterARouterRestartReconnect() async throws {
            _ = try await mesh.unary(fixture, "echo", Echo(value: 1, text: "before"), as: Echo.self)
            let stream = try await mesh.serverStream(fixture, "count", Count(n: 1000, gap_ms: 20), of: Index.self)
            let iterator = stream.makeAsyncIterator()
            _ = try await iterator.next()

            try live.restartRouter()
            // A lost connection fails the calls on it with a retryable unavailable.
            let lost = await meshError { while try await iterator.next() != nil {} }
            XCTAssertEqual(lost?.code, .unavailable)
            XCTAssertEqual(lost?.retryable, true)

            // The next call reconnects (with backoff) within its own timeout.
            let echo = try await mesh.unary(
                fixture, "echo", Echo(value: 2, text: "after"), as: Echo.self, options: CallOptions(timeout: .seconds(10)))
            XCTAssertEqual(echo.value, 2)
        }

        // conformance-scenario: reconnect.dead_socket
        func testCheckConnectionDropsAConnectionThatStoppedAnswering() async throws {
            _ = try await mesh.unary(fixture, "echo", Echo(value: 1, text: "x"), as: Echo.self)
            let alive = await mesh.checkConnection(timeout: .seconds(2))
            XCTAssertTrue(alive)

            let stream = try await mesh.serverStream(fixture, "count", Count(n: 1000, gap_ms: 20), of: Index.self)
            let iterator = stream.makeAsyncIterator()
            _ = try await iterator.next()
            // What an app finds after the system suspended it: a socket nobody answers.
            live.pauseRouter()
            let dead = await mesh.checkConnection(timeout: .milliseconds(300))
            live.resumeRouter()
            XCTAssertFalse(dead)
            let lost = await meshError { while try await iterator.next() != nil {} }
            XCTAssertEqual(lost?.code, .unavailable)
            XCTAssertEqual(lost?.retryable, true)

            let echo = try await mesh.unary(
                fixture, "echo", Echo(value: 3, text: "again"), as: Echo.self, options: CallOptions(timeout: .seconds(10)))
            XCTAssertEqual(echo.value, 3)
        }

        func testCheckConnectionWithoutAConnection() async {
            let fresh = try! live.mesh()
            let connected = await fresh.checkConnection()
            XCTAssertFalse(connected)
        }

        // conformance-scenario: deadline.handshake
        func testTheClientDeadlineCoversAHandshakeNobodyAnswers() async throws {
            let fresh = try live.mesh(MeshOptions(retry: .disabled))
            live.pauseRouter()
            defer { live.resumeRouter() }
            let started = ContinuousClock.now
            let error = await meshError {
                _ = try await fresh.unary(
                    fixture, "echo", Echo(value: 1, text: "x"), as: Echo.self,
                    options: CallOptions(timeout: .milliseconds(200)))
            }
            XCTAssertEqual(error?.code, .deadlineExceeded)
            XCTAssertEqual(error?.source, "client")
            XCTAssertLessThan(ContinuousClock.now - started, .seconds(3), "timeout + grace (1 s), not the handshake timeout")
        }

        // conformance-scenario: deadline.connect
        func testTheClientDeadlineCoversConnecting() async throws {
            // Nothing listens on this port: connecting fails fast and retryably.
            let nowhere = try Mesh(Router("ws://127.0.0.1:1"), options: MeshOptions(retry: .disabled))
            let error = await meshError {
                _ = try await nowhere.unary(fixture, "echo", Echo(value: 1, text: "x"), as: Echo.self)
            }
            XCTAssertEqual(error?.code, .unavailable)
            XCTAssertEqual(error?.retryable, true)
        }

        // conformance-scenario: reconnect.failover
        func testFailoverToTheNextEndpoint() async throws {
            let mesh = try Mesh(Router(urls: ["ws://127.0.0.1:1", live.routerURL]))
            defer { Task { await mesh.close() } }
            let echo = try await mesh.unary(fixture, "echo", Echo(value: 4, text: "second"), as: Echo.self)
            XCTAssertEqual(echo.value, 4)
            let endpoint = await mesh.endpoint
            XCTAssertEqual(endpoint.absoluteString, live.routerURL)
        }
    }
#endif
