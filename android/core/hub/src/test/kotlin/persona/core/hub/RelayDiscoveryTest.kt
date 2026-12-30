package persona.core.hub

import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Socket
import java.net.SocketAddress
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.TimeUnit
import javax.net.SocketFactory
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.cancel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okhttp3.mockwebserver.Dispatcher
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.RecordedRequest
import okhttp3.tls.HandshakeCertificates
import okhttp3.tls.HeldCertificate
import org.junit.Assert.*
import org.junit.Test
import persona.core.contracts.Endpoint
import persona.core.contracts.api.ConnectionState
import persona.core.contracts.api.EndpointOverrides
import persona.core.contracts.api.HubAccess

class RelayDiscoveryTest {
    private val loopback = InetAddress.getLoopbackAddress()
    private val prefix = "/r/${"a".repeat(64)}/${"b".repeat(64)}"
    private val relayCert = HeldCertificate.Builder().addSubjectAlternativeName(loopback.hostAddress!!).build()
    private val hubCert = HeldCertificate.Builder().build()
    private val pin = spkiFingerprint(hubCert.certificate)
    private val requests = CopyOnWriteArrayList<Pair<String, RecordedRequest>>()
    private val relay = MockWebServer()
    private val hub = MockWebServer()
    private fun lan(last: Int) = "https://" + listOf(10, 0, 0, last).joinToString(".") + ":${hub.port}"
    private val channel get() = relay.url(prefix).newBuilder().host(loopback.hostAddress!!).build().toString()
    @Volatile private var address = 2
    @Volatile private var localId = "test-hub"
    @Volatile private var localHealth = true
    private var slowLan = false
    @Volatile private var localSocket = true
    @Volatile private var directory: (() -> String)? = null
    private fun answer(id: String = "test-hub", fp: String = pin, url: String = lan(address)) =
        """{"hub_id":"$id","tls_port":${hub.port},"fp":"$fp","endpoints":[{"kind":"lan","url":"$url"}]}"""

    private fun serve(server: MockWebServer, cert: HeldCertificate, base: String) {
        server.useHttps(HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false)
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val path = request.requestUrl!!.encodedPath
                val local = server === hub
                requests += (if (local) "lan" else "relay") to request
                return when (path) {
                    "$base/api/v1/endpoints" -> MockResponse().setBody(directory?.invoke() ?: answer())
                    "$base/api/v1/health" -> if (local && !localHealth) MockResponse().setResponseCode(503)
                        else MockResponse().setBody("""{"ok":true,"hub_id":"${if (local) localId else "test-hub"}"}""")
                            .apply { if (local && slowLan) setHeadersDelay(3, TimeUnit.SECONDS) }
                    "$base/api/v1/ws" -> if (local && !localSocket) MockResponse().setResponseCode(502)
                        else MockResponse().withWebSocketUpgrade(object : WebSocketListener() {
                            override fun onOpen(webSocket: WebSocket, response: Response) {
                                webSocket.send("""{"type":"hello","hub_id":"test-hub","features":[],"endpoints":[]}""")
                            }
                        })
                    else -> MockResponse().setResponseCode(404)
                }
            }
        }
        server.start(loopback, 0)
    }

    /** Requests retain the directory IP for TLS and routing. No test traffic leaves loopback. */
    private val sockets = object : SocketFactory() {
        override fun createSocket(): Socket = object : Socket() {
            override fun connect(endpoint: SocketAddress, timeout: Int) =
                super.connect(InetSocketAddress(loopback, (endpoint as InetSocketAddress).port), timeout)
        }
        override fun createSocket(host: String, port: Int) = error("unused")
        override fun createSocket(host: InetAddress, port: Int) = error("unused")
        override fun createSocket(host: String, port: Int, local: InetAddress, localPort: Int) = error("unused")
        override fun createSocket(host: InetAddress, port: Int, local: InetAddress, localPort: Int) = error("unused")
    }

    private fun scenario(recheck: Long = 60_000, disabled: Boolean = false,
                         check: suspend OkHttpHubConnection.() -> Unit) = runBlocking<Unit> {
        relay.use {
            hub.use {
                serve(relay, relayCert, prefix)
                serve(hub, hubCert, "")
                val config = HubConnectionConfig("test-hub", null, "device",
                    listOf(Endpoint(channel, "name"), Endpoint(lan(1), "lan")), "test")
                val client = HubHttpClient("test-hub", null, "test", socketFactory = sockets, systemTrust = {
                    HandshakeCertificates.Builder().addTrustedCertificate(relayCert.certificate).build().trustManager
                })
                OkHttpHubConnection(config, HubNetwork("offline", available = false), http = client,
                    recheckMillis = recheck, access = { HubAccess("id", "secret") }).use { connection ->
                    if (disabled) connection.updateOverrides(EndpointOverrides(disabled = setOf(endpointKey(lan(2)))))
                    connection.updateNetwork(HubNetwork("wifi"))
                    withTimeout(8_000) {
                        connection.state.first { it == ConnectionState.Online }
                        connection.check()
                    }
                }
            }
        }
    }

    @Test fun lookupPrecedesPinnedLanAndCredentialsStayScoped() = scenario {
        assertEquals(lan(2), route.value!!.endpoint.url)
        assertEquals(listOf("relay", "lan", "lan"), requests.map { it.first })
        val query = requests.first().second
        assertEquals("$prefix/api/v1/endpoints", query.path)
        assertEquals("Bearer device", query.getHeader("Authorization"))
        assertEquals("secret", query.getHeader(HubAccess.ClientSecretHeader))
        requests.drop(1).forEach { (_, r) ->
            assertNull(r.getHeader(HubAccess.ClientSecretHeader))
            assertNull(r.getHeader(HubAccess.ClientIdHeader))
        }
        assertNull(requests[1].second.getHeader("Authorization"))
        assertEquals("Bearer device", requests[2].second.getHeader("Authorization"))
        assertFalse(candidates().any { it.url == lan(1) })
        address = 3
        updateNetwork(HubNetwork("different"))
        route.first { it?.endpoint?.url == lan(3) }
        assertFalse(candidates().any { it.url == lan(2) })
    }

    @Test fun relaySurvivesFailedLanAndRechecksForRecovery() {
        localHealth = false
        scenario(recheck = 250) {
            assertEquals(channel, route.value!!.endpoint.url)
            assertTrue(requests.any { it.first == "lan" })
            localHealth = true
            route.first { it?.endpoint?.url == lan(2) }
        }
    }

    @Test fun directoryRefreshUpdatesSettingsWhileRelayStaysConnected() {
        localHealth = false
        scenario(recheck = 250) {
            val scope = CoroutineScope(Dispatchers.Default)
            try {
                val settings = HubEndpointSettings(this, MutableStateFlow(EndpointOverrides()),
                    { error("Discovery must not persist overrides") }, scope)
                val initial = settings.state.first { state -> state.entries.any { it.url == lan(2) } }
                assertEquals(channel, initial.activeUrl)
                val generation = currentHello.value!!.generation
                address = 3
                val refreshed = settings.state.first { state -> state.entries.any { it.url == lan(3) } }
                assertFalse(refreshed.entries.any { it.url == lan(2) })
                assertEquals(channel, refreshed.activeUrl)
                assertEquals(generation, currentHello.value!!.generation)
            } finally {
                scope.cancel()
            }
        }
    }

    @Test fun slowHealthyLanTimesOutAndFallsBack() {
        slowLan = true
        scenario {
            assertEquals(channel, route.value!!.endpoint.url)
            assertEquals("/api/v1/health", requests.single { it.first == "lan" }.second.path)
            assertTrue(requests.any { it.first == "relay" && it.second.requestUrl!!.encodedPath.endsWith("/ws") })
        }
    }

    @Test fun healthyLanWithFailedUpgradeYieldsToRelay() {
        localSocket = false
        scenario {
            assertEquals(channel, route.value!!.endpoint.url)
            assertEquals(1, requests.count { it.first == "lan" && it.second.requestUrl!!.encodedPath == "/api/v1/ws" })
        }
    }

    @Test fun wrongHubDoesNotSupplyCandidates() {
        directory = { answer(id = "different") }
        scenario {
            assertEquals(channel, route.value!!.endpoint.url)
            assertTrue(requests.none { it.first == "lan" })
            assertEquals(listOf(channel), candidates().map { it.url })
        }
    }

    @Test fun wrongPinSendsNoLanRequests() {
        directory = { answer(fp = spkiFingerprint(relayCert.certificate)) }
        scenario {
            assertEquals(channel, route.value!!.endpoint.url)
            assertTrue(requests.none { it.first == "lan" })
        }
    }

    @Test fun malformedDirectoryKeepsRelayAvailable() {
        directory = { "not json" }
        scenario { assertEquals(channel, route.value!!.endpoint.url) }
    }

    @Test fun foreignLanHealthNeverGetsDeviceToken() {
        localId = "different"
        scenario {
            assertEquals(channel, route.value!!.endpoint.url)
            val health = requests.single { it.first == "lan" }.second
            assertEquals("/api/v1/health", health.path)
            assertNull(health.getHeader("Authorization"))
        }
    }

    @Test fun nonPrivateEndpointIsRejected() {
        directory = { answer(url = "https://example.org:${hub.port}") }
        scenario {
            assertEquals(listOf(channel), candidates().map { it.url })
            assertTrue(requests.none { it.first == "lan" })
        }
    }

    @Test fun disabledLanIsNeverProbed() = scenario(disabled = true) {
        assertEquals(channel, route.value!!.endpoint.url)
        assertTrue(requests.none { it.first == "lan" })
        assertTrue(candidates().any { it.url == lan(2) })
    }
}
