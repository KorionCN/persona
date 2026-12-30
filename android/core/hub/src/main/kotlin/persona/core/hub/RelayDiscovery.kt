package persona.core.hub

import java.net.Inet4Address
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CancellationException
import okhttp3.HttpUrl
import okhttp3.Request
import persona.core.contracts.Endpoint
import persona.core.contracts.EndpointsResponse
import persona.core.contracts.JsonCodec

private val relayPath = Regex("/r/[0-9a-f]{64}/[0-9a-f]{64}/?")
private const val MAX_DIRECTORY_BYTES = 64 * 1024L

/** Only the paired HTTPS channel can supply the hub's private addresses and TLS identity. */
internal fun Endpoint.relayBase(): HttpUrl? = runCatching { baseUrl() }.getOrNull()
    ?.takeIf { it.isHttps && relayPath.matches(it.encodedPath) }

internal fun Endpoint.privateV4(): Boolean {
    val address = runCatching { literalAddress(baseUrl().host) }.getOrNull()
    return address is Inet4Address && address.isSiteLocalAddress
}

internal data class RelayDirectory(val pin: String, val addresses: List<Endpoint>) {
    val keys = addresses.mapTo(HashSet()) { endpointKey(it.url) }
}

/** Older hubs or an unavailable directory must not prevent dialing the relay itself. */
internal suspend fun HubHttpClient.relayDirectory(base: HttpUrl, config: HubConnectionConfig): RelayDirectory? {
    val request = Request.Builder().url(base.hubUrl("/api/v1/endpoints"))
        .header("Authorization", "Bearer ${config.token}")
        .header("Cache-Control", "no-store")
        .build()
    return try {
        val call = client.newCall(request)
        call.timeout().timeout(3, TimeUnit.SECONDS)
        call.awaitResponse(buffered = false).use { response ->
            if (!response.isSuccessful) return null
            val source = response.body?.source() ?: return null
            if (source.request(MAX_DIRECTORY_BYTES + 1)) return null
            val reply = JsonCodec.decodeFromString<EndpointsResponse>(source.readUtf8())
            if (config.hubId.isNullOrBlank() || reply.hubId != config.hubId) return null
            val pin = reply.fp ?: return null
            if (config.fingerprint != null && pin != config.fingerprint) return null
            SpkiTrustManager.decodePin(pin)
            val addresses = reply.endpoints.asSequence().filter { endpoint ->
                if (endpoint.kind != "lan" || !endpoint.privateV4()) return@filter false
                val url = endpoint.baseUrl()
                url.isHttps && url.port == reply.tlsPort && url.encodedPath == "/" &&
                    (endpoint.scheme == null || endpoint.scheme == url.scheme) &&
                    (endpoint.port == null || endpoint.port == url.port)
            }.distinctBy { endpointKey(it.url) }.take(4).toList()
            RelayDirectory(pin, addresses)
        }
    } catch (cancelled: CancellationException) {
        throw cancelled
    } catch (_: Exception) {
        null
    }
}
