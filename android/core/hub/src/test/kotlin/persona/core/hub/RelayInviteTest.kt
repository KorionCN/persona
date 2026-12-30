package persona.core.hub

import java.net.InetAddress
import java.net.URLEncoder
import java.security.MessageDigest
import kotlinx.coroutines.runBlocking
import okhttp3.Dns
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.tls.HandshakeCertificates
import okhttp3.tls.HeldCertificate
import org.junit.Assert.*
import org.junit.Test
import persona.core.contracts.api.HubAccess
import persona.core.contracts.api.PairingException
import persona.core.contracts.api.PairingFailure

class RelayInviteTest {
    private val code = "jp_" + "1".repeat(64)
    private val fp = "A".repeat(43)
    private val channel = "2".repeat(64)
    private val ticket = "/r/$channel/${"3".repeat(64)}"
    private val pairing = "persona://pair?url=https://hub.example.org:19443&token=$code&hub=test&fp=$fp&tls=19443"
    private val info = """{"hub":"test","fp":"$fp","channel":"${"4".repeat(64)}","client_token":"${"5".repeat(64)}","access_id":"${"6".repeat(64)}","access_secret":"${"7".repeat(64)}"}"""
    private fun invite(url: String) = "&relay=" + URLEncoder.encode(url, "UTF-8")

    @Test fun ordinaryCodesStillWorkAndInvalidEnrollmentFailsClosed() {
        assertNull(HubPairingLink.parse(pairing).relayInvite)
        val relay = invite("https://relay.example.org$ticket")
        for (invalid in listOf(pairing + relay + relay, pairing.replace("&fp=$fp", "") + relay,
            pairing + invite("http://relay.example.org$ticket"), pairing + invite("https://relay.example.org$ticket/x"),
            pairing + invite("https://user@relay.example.org$ticket"), pairing + invite("https://localhost$ticket"),
            pairing + invite("https://relay.example.org$ticket?next=x"))) {
            assertThrows(PairingException::class.java) { HubPairingLink.parse(invalid) }
        }
    }

    @Test fun exchangeKeepsTheHubPinAndScopesAccessToTheSameOrigin() = runBlocking<Unit> {
        val cert = HeldCertificate.Builder().addSubjectAlternativeName("relay.example.org").build()
        MockWebServer().use { server ->
            server.useHttps(HandshakeCertificates.Builder().heldCertificate(cert).build().sslSocketFactory(), false)
            server.start(InetAddress.getLoopbackAddress(), 0)
            val base = "https://relay.example.org:${server.port}"
            val input = HubPairingLink.parse(pairing + invite(base + ticket))
            val dns = object : Dns {
                override fun lookup(hostname: String) = listOf(InetAddress.getLoopbackAddress())
            }
            HubHttpClient("test", null, "test", dns = dns, systemTrust = {
                HandshakeCertificates.Builder().addTrustedCertificate(cert.certificate).build().trustManager
            }).use { http ->
                server.enqueue(MockResponse().setBody(info))
                val result = http.exchangeInvite(input)
                val lookup = server.takeRequest()
                assertEquals("$ticket/api/v1/relay/pair", lookup.path)
                assertEquals(channel, lookup.getHeader(HubAccess.ClientIdHeader))
                assertEquals(MessageDigest.getInstance("SHA-256").digest(code.toByteArray())
                    .joinToString("") { "%02x".format(it) }, lookup.getHeader(HubAccess.ClientSecretHeader))
                assertNull(lookup.getHeader("Authorization"))
                assertFalse(lookup.headers.toString().contains(code))
                assertEquals(fp, result.fp)
                assertEquals(code, result.token)
                assertNull(result.relayInvite)
                assertEquals(HubAccess("6".repeat(64), "7".repeat(64)), result.access)
                assertEquals(listOf("$base/r/${"4".repeat(64)}/${"5".repeat(64)}"), HubPairingClient.addresses(result))
                assertNotNull(HubPairingClient.systemTrustedOrigin(result))
                assertFalse(result.toString().contains(result.access!!.clientSecret))
                for ((response, reason) in listOf(
                    MockResponse().setBody(info.replace("test", "other")) to PairingFailure.Certificate,
                    MockResponse().setBody(info.replace("4".repeat(64), "../x")) to PairingFailure.InvalidCode,
                    MockResponse().setResponseCode(410) to PairingFailure.Expired,
                    MockResponse().setResponseCode(503) to PairingFailure.Expired,
                )) {
                    server.enqueue(response)
                    val ex = runCatching { http.exchangeInvite(input) }.exceptionOrNull()
                    assertEquals(reason, (ex as? PairingException)?.reason)
                }
            }
        }
    }
}
