package persona.core.hub

import java.security.MessageDigest
import java.util.concurrent.TimeUnit
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import okhttp3.HttpUrl.Companion.toHttpUrl
import okhttp3.Request
import persona.core.contracts.JsonCodec
import persona.core.contracts.api.HubAccess
import persona.core.contracts.api.PairingException
import persona.core.contracts.api.PairingFailure
import persona.core.contracts.api.PairingRequest

/** Use an isolated, system-trusted client. Neither the Hub code nor existing access headers go to enrollment. */
suspend fun redeemRelayInvite(request: PairingRequest, version: String): PairingRequest =
    HubHttpClient(request.hub, null, version).use { it.exchangeInvite(request) }

internal suspend fun HubHttpClient.exchangeInvite(input: PairingRequest): PairingRequest {
    val request = HubPairingLink.validate(input)
    val base = requireNotNull(request.relayInvite).toHttpUrl()
    val proof = MessageDigest.getInstance("SHA-256").digest(request.token.toByteArray())
        .joinToString("") { "%02x".format(it) }
    val lookup = Request.Builder().url(base.hubUrl("/api/v1/relay/pair"))
        .header(HubAccess.ClientIdHeader, base.pathSegments[1])
        .header(HubAccess.ClientSecretHeader, proof)
        .header("Cache-Control", "no-store").build()
    val call = client.newCall(lookup)
    call.timeout().timeout(10, TimeUnit.SECONDS)
    val reply = try {
        call.awaitResponse(buffered = false).use { response ->
            if (response.code in setOf(401, 403, 404, 410, 503)) throw PairingException(PairingFailure.Expired)
            if (response.code != 200) throw HubFailure.from(response)
            val source = response.body?.source() ?: invalidInvite()
            if (source.request(4097)) invalidInvite()
            JsonCodec.parseToJsonElement(source.readUtf8()) as? JsonObject ?: invalidInvite()
        }
    } catch (e: HubFailure) {
        if (e.kind == HubError.AccessRequired || e.kind == HubError.AccessRejected) throw PairingException(PairingFailure.Expired)
        throw e
    }
    fun value(name: String) = (reply[name] as? JsonPrimitive)?.takeIf { it.isString }?.content ?: invalidInvite()
    fun key(name: String) = value(name).takeIf { it.matches(Regex("[0-9a-f]{64}")) } ?: invalidInvite()
    if (value("hub") != request.hub || value("fp") != request.fp) throw PairingException(PairingFailure.Certificate)
    // The response cannot redirect pairing to a different origin or choose an arbitrary path.
    val main = base.newBuilder().encodedPath("/r/${key("channel")}/${key("client_token")}").build()
    if (main.pathSegments[1] == base.pathSegments[1]) invalidInvite()
    return request.copy(url = main.toString(), relayInvite = null, alt = emptyList(),
        access = HubAccess(key("access_id"), key("access_secret")))
}

private fun invalidInvite(): Nothing = throw PairingException(PairingFailure.InvalidCode)
