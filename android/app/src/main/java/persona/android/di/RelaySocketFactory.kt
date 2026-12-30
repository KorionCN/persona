package persona.android.di

import java.io.IOException
import java.util.UUID
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import okio.ByteString.Companion.encodeUtf8
import persona.core.hub.hubPath

private const val OFFER = "X-Persona-Stream-Handoff"
private const val PREVIOUS = "X-Persona-Stream-Previous"
private val relayPrefix = Regex("/r/[0-9a-f]{64}/[0-9a-f]{64}/?")
private fun control(id: String, action: String) = "persona-stream/1:$id:$action".encodeUtf8()

/** Only the exact paired HTTPS relay may request a physical socket change. */
internal class RelaySocketFactory(
    endpoint: String?,
    private val delegate: () -> WebSocket.Factory,
) : WebSocket.Factory {
    private val relay = endpoint?.toHttpUrlOrNull()?.takeIf {
        it.isHttps && it.username.isEmpty() && it.password.isEmpty() && it.query == null &&
            it.fragment == null && relayPrefix.matches(it.encodedPath)
    }

    override fun newWebSocket(request: Request, listener: WebSocketListener): WebSocket {
        val factory = delegate()
        if (relay?.hubPath(request.url) != "/api/v1/ws") return factory.newWebSocket(request, listener)
        return RelaySocket(factory, request, listener).apply { connect() }
    }
}

/**
 * Keep one logical identity for the hub connection. The relay requests renewal
 * over the current socket. Only the last frame on that socket activates the
 * new reader. No application message is replayed.
 */
private class RelaySocket(
    private val factory: WebSocket.Factory,
    private val request: Request,
    private val listener: WebSocketListener,
) : WebSocket {
    private val lock = Any()
    private var reader = Link()
    private var writer = reader
    private var standby: Link? = null
    private var stopped = false
    private var deadline: Job? = null

    fun connect() = reader.dial(null)

    override fun request() = request
    override fun queueSize() = synchronized(lock) {
        writer.ws.queueSize() + if (reader !== writer) reader.ws.queueSize() else 0L
    }
    override fun send(text: String) = synchronized(lock) { !stopped && writer.ws.send(text) }
    override fun send(bytes: ByteString) = synchronized(lock) { !stopped && writer.ws.send(bytes) }

    override fun close(code: Int, reason: String?): Boolean {
        val (outgoing, unused) = synchronized(lock) {
            if (stopped) return false
            stopped = true
            deadline?.cancel()
            standby?.gate?.countDown()
            writer.ws to if (writer !== reader) reader.ws else standby?.socket
        }
        unused?.cancel()
        return outgoing.close(code, reason)
    }

    override fun cancel() {
        val sockets = synchronized(lock) {
            stopped = true
            deadline?.cancel()
            standby?.gate?.countDown()
            listOfNotNull(reader.socket, standby?.socket)
        }
        sockets.forEach { it.cancel() }
    }

    private fun begin(link: Link) {
        val next = Link()
        val abandoned = synchronized(lock) {
            if (stopped || link !== reader || reader !== writer) return
            // A repeated offer retires an uncommitted, stalled handshake.
            standby.also { standby = next }
        }
        abandoned?.socket?.cancel()
        try {
            next.dial(link.id)
        } catch (error: RuntimeException) {
            fail(next, error)
        }
    }

    private fun fail(link: Link, error: Throwable, response: Response? = null, awaitingAck: Boolean = false) {
        val notify = synchronized(lock) {
            when {
                stopped || (awaitingAck && link !== standby) -> false
                link !== reader && link !== writer -> {
                    if (link === standby) standby = null
                    false
                }
                else -> {
                    stopped = true
                    true
                }
            }
        }
        if (notify) {
            cancel()
            listener.onFailure(this, error, response)
        } else {
            response?.body?.close()
        }
    }

    private inner class Link : WebSocketListener() {
        val id = UUID.randomUUID().toString()
        private val started = System.nanoTime()
        val gate = CountDownLatch(1)
        val offer = control(id, "renew")
        @Volatile var socket: WebSocket? = null
        val ws get() = checkNotNull(socket)

        fun dial(previous: String?) {
            val builder = request.newBuilder().header(OFFER, id)
            if (previous != null) {
                builder.header(PREVIOUS, previous)
                builder.url(request.url.newBuilder().addPathSegment("renew").build())
            }
            val created = factory.newWebSocket(builder.build(), this)
            val retired = synchronized(lock) {
                socket = created
                stopped || (this !== reader && this !== standby)
            }
            if (retired) created.cancel()
        }

        override fun onOpen(webSocket: WebSocket, response: Response) {
            val active = synchronized(lock) {
                socket = webSocket
                when {
                    stopped -> false
                    this === reader -> true
                    this !== standby -> false
                    // Leave margin on the relay's 20-second standby lease. A
                    // queued write may otherwise delay the marker past expiry.
                    System.nanoTime() - started >= TimeUnit.SECONDS.toNanos(10) || reader.ws.queueSize() != 0L -> {
                        standby = null
                        false
                    }
                    // Enqueue after the final application write. The cloud
                    // pauses the new receiver until it consumes this marker.
                    reader.ws.send(control(id, "commit")) -> {
                        writer = this
                        deadline = CoroutineScope(Dispatchers.Default).launch {
                            delay(30_000)
                            fail(this@Link, IOException("Relay acknowledgment timed out"), awaitingAck = true)
                        }
                        return
                    }
                    else -> {
                        standby = null
                        false
                    }
                }
            }
            if (active) listener.onOpen(this@RelaySocket, response) else webSocket.cancel()
        }

        // Only the new socket's OkHttp reader may wait. Do not hold the
        // send lock while waiting or delivering a backpressured hub frame.
        private fun canRead(): Boolean {
            synchronized(lock) {
                if (stopped) return false
                if (this === reader) return true
                if (this !== writer) return false
            }
            val ready = try {
                gate.await(30, TimeUnit.SECONDS)
            } catch (_: InterruptedException) {
                Thread.currentThread().interrupt()
                false
            }
            if (!ready) fail(this, IOException("Relay switch timed out"))
            return synchronized(lock) { !stopped && this === reader }
        }

        override fun onMessage(webSocket: WebSocket, text: String) {
            if (canRead()) listener.onMessage(this@RelaySocket, text)
        }

        override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
            if (!canRead()) return
            if (bytes == offer) return begin(this)
            synchronized(lock) {
                val next = standby
                if (next != null && next === writer && bytes == control(next.id, "ack")) {
                    deadline?.cancel()
                    deadline = null
                    reader = next
                    standby = null
                    next.gate.countDown()
                    return
                }
            }
            listener.onMessage(this@RelaySocket, bytes)
        }

        override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
            val active = synchronized(lock) { !stopped && this === reader }
            if (active) listener.onClosing(this@RelaySocket, code, reason)
            else {
                webSocket.close(1000, null)
                fail(this, IOException("Relay standby closed"))
            }
        }

        override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
            if (synchronized(lock) { this === writer }) listener.onClosed(this@RelaySocket, code, reason)
        }

        override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
            fail(this, t, response)
        }
    }
}
