import Foundation
import XCTest

@testable import MeshCall

private final class FakeEdgeState: @unchecked Sendable {
    private let lock = NSLock()
    var down = false
    var activeSockets: [FakeEdgeSocket] = []
    let peersProvider: @Sendable () -> [[String: JSONValue]]

    init(peersProvider: @escaping @Sendable () -> [[String: JSONValue]]) {
        self.peersProvider = peersProvider
    }

    func setDown(_ value: Bool) {
        let sockets = lock.withLock { () -> [FakeEdgeSocket] in
            down = value
            return value ? activeSockets : []
        }
        for socket in sockets {
            socket.drop()
        }
    }

    var isDown: Bool { lock.withLock { down } }

    func register(_ socket: FakeEdgeSocket) {
        lock.withLock { activeSockets.append(socket) }
    }

    func unregister(_ socket: FakeEdgeSocket) {
        lock.withLock { activeSockets.removeAll { $0 === socket } }
    }
}

private final class FakeEdgeSocket: WebSocketConnection, @unchecked Sendable {
    private let lock = NSLock()
    private let edge: FakeEdgeState
    private var incoming: [Data] = []
    private var waiters: [CheckedContinuation<Data, Error>] = []
    private var closedError: Error?

    init(_ edge: FakeEdgeState) {
        self.edge = edge
        edge.register(self)
    }

    func open() async throws {
        if edge.isDown {
            throw SocketClosed(code: 1006, reason: "", status: nil, underlying: "edge down")
        }
    }

    func send(_ text: String) async throws {
        let frame = try Frame.decode(Data(text.utf8))
        switch frame.kind {
        case "hello":
            push(Frame("hello.ack", ["protocol": .string(protocolVersion), "connection_id": "c1"]))
        case "ping":
            push(Frame("pong", ["nonce": frame["nonce"] ?? ""]))
        case "call.open":
            let callID = frame.callID ?? ""
            let service = frame["service"]?.stringValue ?? ""
            let method = frame["method"]?.stringValue ?? ""
            if service == endpointsService && method == "list" {
                let entries = edge.peersProvider().map { JSONValue.object($0) }
                push(
                    Frame(
                        "call.result",
                        [
                            "call_id": .string(callID),
                            "payload": [
                                "endpoints": .array(entries),
                                "refresh_after_seconds": .int(60),
                            ],
                        ]))
            } else {
                push(Frame("call.result", ["call_id": .string(callID), "payload": ["ok": .bool(true)]]))
            }
        default:
            break
        }
    }

    func receive() async throws -> Data {
        try await withCheckedThrowingContinuation { continuation in
            let action: Result<Data, Error>? = lock.withLock {
                if !incoming.isEmpty {
                    return .success(incoming.removeFirst())
                }
                if let closedError {
                    return .failure(closedError)
                }
                waiters.append(continuation)
                return nil
            }
            if let action {
                continuation.resume(with: action)
            }
        }
    }

    func close(code: Int, reason: String) {
        finish(SocketClosed(code: code, reason: reason, status: nil, underlying: nil))
    }

    func drop() {
        finish(SocketClosed(code: 1006, reason: "", status: nil, underlying: "edge stopped"))
    }

    private func push(_ frame: Frame) {
        guard let text = try? frame.encoded() else { return }
        let data = Data(text.utf8)
        let waiter: CheckedContinuation<Data, Error>? = lock.withLock {
            if closedError != nil { return nil }
            if !waiters.isEmpty {
                return waiters.removeFirst()
            }
            incoming.append(data)
            return nil
        }
        waiter?.resume(returning: data)
    }

    private func finish(_ error: Error) {
        edge.unregister(self)
        let pending = lock.withLock { () -> [CheckedContinuation<Data, Error>] in
            guard closedError == nil else { return [] }
            closedError = error
            let copy = waiters
            waiters = []
            return copy
        }
        for waiter in pending {
            waiter.resume(throwing: error)
        }
    }
}

final class EndpointsTests: XCTestCase {
    func testFilterDiscoveredEndpointsExcludesActiveNodeAndNeverDowngradesTLS() throws {
        let activeWSS = URL(string: "wss://edge1.example:8765")!
        let payload: JSONValue = [
            "endpoints": [
                ["url": "wss://edge1.example:8765", "node": "n1"],
                ["url": "wss://edge1-alt.example:8765", "node": "n1"],
                ["url": "ws://insecure.example:8765", "node": "n2"],
                ["url": "unix:///tmp/ignore.sock", "node": "n3"],
                ["url": "wss://edge2.example:8765", "node": "n2"],
                ["url": "wss://edge2.example:8765", "node": "n2"],
                ["url": "wss://edge3.example:8765", "node": "n3"],
            ],
            "refresh_after_seconds": 15,
        ]
        let filtered = filterDiscoveredEndpoints(activeURL: activeWSS, payload: payload)
        XCTAssertEqual(
            filtered,
            DiscoveredEndpoints(
                others: [
                    URL(string: "wss://edge2.example:8765")!,
                    URL(string: "wss://edge3.example:8765")!,
                ],
                refreshAfter: .seconds(15)))

        let activeWS = URL(string: "ws://edge1.example:8765")!
        let wsPayload: JSONValue = [
            "endpoints": [
                ["url": "ws://edge1.example:8765", "node": "n1"],
                ["url": "ws://edge2.example:8765", "node": "n2"],
                ["url": "wss://edge3.example:8765", "node": "n3"],
            ],
            "refresh_after_seconds": 0,
        ]
        let wsFiltered = filterDiscoveredEndpoints(activeURL: activeWS, payload: wsPayload)
        XCTAssertEqual(
            wsFiltered,
            DiscoveredEndpoints(
                others: [
                    URL(string: "ws://edge2.example:8765")!,
                    URL(string: "wss://edge3.example:8765")!,
                ],
                refreshAfter: .seconds(60)))
    }

    func testBuildFailoverEndpointsOrder() {
        let a = URL(string: "ws://edge1.example:8765")!
        let b = URL(string: "ws://edge2.example:8765")!
        let c = URL(string: "ws://edge3.example:8765")!
        let ordered = buildFailoverEndpoints(discovered: [b, c], configured: [a, c], cursor: 0, activeURL: a)
        XCTAssertEqual(ordered, [b, c, a])
    }

    func testClientAutomaticallyFailsOverToDiscoveredEndpoint() async throws {
        let urlA = URL(string: "ws://edge-a.invalid:8765")!
        let urlB = URL(string: "ws://edge-b.invalid:8765")!
        let edgeA = FakeEdgeState {
            [
                ["url": .string(urlA.absoluteString), "node": "na"],
                ["url": .string(urlB.absoluteString), "node": "nb"],
            ]
        }
        let edgeB = FakeEdgeState {
            [
                ["url": .string(urlB.absoluteString), "node": "nb"],
            ]
        }

        let policy = ReconnectPolicy(initialDelay: .milliseconds(10), maxDelay: .milliseconds(50))
        let core = try ClientCore(endpoints: [urlA], options: MeshOptions(reconnect: policy)) { url, _ in
            FakeEdgeSocket(url == urlA ? edgeA : edgeB)
        }
        let mesh = Mesh(core: core)
        defer { Task { await mesh.close() } }

        let first: [String: Bool] = try await mesh.unary("demo.v1.Echo", "ping", [String: String]())
        XCTAssertEqual(first["ok"], true)

        var discovered: [URL] = []
        for _ in 0..<200 {
            discovered = await core.discoveredEndpoints
            if discovered == [urlB] { break }
            try await Task.sleep(for: .milliseconds(10))
        }
        XCTAssertEqual(discovered, [urlB])

        edgeA.setDown(true)
        for _ in 0..<200 {
            if !(await core.isConnected) { break }
            try await Task.sleep(for: .milliseconds(10))
        }

        let second: [String: Bool] = try await mesh.unary("demo.v1.Echo", "ping", [String: String]())
        XCTAssertEqual(second["ok"], true)
        let currentEndpoint = await mesh.endpoint
        XCTAssertEqual(currentEndpoint, urlB)
    }
}
