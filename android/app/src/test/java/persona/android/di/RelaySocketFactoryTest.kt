package persona.android.di

import java.io.IOException
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import kotlin.concurrent.thread
import okhttp3.Protocol
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import okio.ByteString.Companion.encodeUtf8
import org.junit.Assert.*
import org.junit.Test

class RelaySocketFactoryTest {
    private val base = "https://relay.example.org/r/" + "a".repeat(64) + "/" + "b".repeat(64)
    private val sockets = mutableListOf<Physical>()
    private val factory = RelaySocketFactory(base) {
        object : WebSocket.Factory {
            override fun newWebSocket(request: Request, listener: WebSocketListener): WebSocket =
                Physical(request, listener).also(sockets::add)
        }
    }
    private val listener = Recorder()
    private val request = Request.Builder().url("$base/api/v1/ws?features=sample").header("Authorization", "Bearer test").build()

    private class Recorder : WebSocketListener() {
        var opens = 0
        var failures = 0
        var closes = 0
        var current: WebSocket? = null
        val received = mutableListOf<String>()
        override fun onOpen(webSocket: WebSocket, response: Response) { current = webSocket; opens++ }
        override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) { failures++ }
        override fun onClosing(webSocket: WebSocket, code: Int, reason: String) { closes++ }
        override fun onMessage(webSocket: WebSocket, text: String) {
            assertSame(current, webSocket)
            received.add(text)
        }
        override fun onMessage(webSocket: WebSocket, bytes: ByteString) { received.add(bytes.utf8()) }
    }

    private class Physical(private val request: Request, val listener: WebSocketListener) : WebSocket {
        val sent = mutableListOf<String>()
        val id get() = request.header("X-Persona-Stream-Handoff")
        fun control(action: String) = "persona-stream/1:$id:$action".encodeUtf8()
        fun open() = listener.onOpen(this, Response.Builder().request(request).protocol(Protocol.HTTP_1_1)
            .code(101).message("Switching Protocols").build())
        var cancelled = false
        override fun request() = request
        override fun send(bytes: ByteString) = sent.add(bytes.utf8())
        override fun send(text: String) = sent.add(text)
        var queued = 0L
        override fun queueSize() = queued
        override fun cancel() { cancelled = true }
        override fun close(code: Int, reason: String?) = true
    }

    @Test fun directAndOtherOriginsBypassHandoff() {
        for (url in listOf("https://hub.example.org/api/v1/ws", "$base/api/v1/other", base.replace("https:", "http:") + "/api/v1/ws")) {
            val socket = factory.newWebSocket(request.newBuilder().url(url).build(), listener)
            assertSame(sockets.last(), socket)
            assertNull(sockets.last().id)
        }
    }

    @Test fun preservesOneIdentityAndDrainsOldReaderBeforeNewData() {
        val connection = factory.newWebSocket(request, listener)
        val old = sockets.single()
        old.open()
        assertSame(connection, listener.current)
        old.listener.onMessage(old, old.control("renew"))
        val next = sockets.last()
        assertEquals(2, sockets.size)
        assertEquals(old.id, next.request().header("X-Persona-Stream-Previous"))
        assertNotEquals(old.id, next.id)
        assertEquals("Bearer test", next.request().header("Authorization"))
        assertEquals("$base/api/v1/ws/renew?features=sample", next.request().url.toString())
        connection.send("before")
        next.open()
        connection.send("after")
        assertEquals(listOf("before", next.control("commit").utf8()), old.sent)
        assertEquals(listOf("after"), next.sent)
        val started = CountDownLatch(1)
        val done = CountDownLatch(1)
        val early = thread(isDaemon = true) {
            started.countDown()
            next.listener.onMessage(next, "second")
            done.countDown()
        }
        assertTrue(started.await(2, TimeUnit.SECONDS))
        assertFalse(done.await(50, TimeUnit.MILLISECONDS))
        old.listener.onMessage(old, "first")
        old.listener.onMessage(old, next.control("ack"))
        old.listener.onClosing(old, 1000, "done")
        assertTrue(done.await(2, TimeUnit.SECONDS))
        early.join(1000)
        assertEquals(listOf("first", "second"), listener.received)
        assertEquals(1, listener.opens)
        assertEquals(0, listener.failures + listener.closes)
        next.listener.onMessage(next, next.control("renew"))
        assertEquals(3, sockets.size)
        connection.cancel()
        assertTrue(next.cancelled && sockets.last().cancelled)
    }

    @Test fun failedPreparationRetainsSocketAndAmbiguousFailureNeverReplays() {
        val connection = factory.newWebSocket(request, listener)
        val old = sockets.single()
        old.open()
        old.listener.onMessage(old, "application binary".encodeUtf8())
        assertEquals(listOf("application binary"), listener.received)
        old.listener.onMessage(old, old.control("renew"))
        val failed = sockets.last()
        failed.listener.onFailure(failed, IOException(), null)
        assertTrue(connection.send("still active"))
        assertEquals(0, listener.failures)
        old.listener.onMessage(old, old.control("renew"))
        val next = sockets.last()
        next.open()
        assertTrue(connection.send("once"))
        next.listener.onFailure(next, IOException(), null)
        old.listener.onFailure(old, IOException(), null)
        assertEquals(1, listener.failures)
        assertFalse(connection.send("stopped"))
        assertEquals(listOf("once"), next.sent)
        assertTrue(next.cancelled && old.cancelled)
    }

    @Test fun pendingWritesDeferTheSwitchWithoutInterruptingTheReader() {
        val connection = factory.newWebSocket(request, listener)
        val old = sockets.single()
        old.open()
        old.queued = 99L
        old.listener.onMessage(old, old.control("renew"))
        val abandoned = sockets.last()
        abandoned.open()
        assertTrue(abandoned.cancelled)
        assertTrue(connection.send("old"))
        assertEquals(listOf("old"), old.sent)
        old.queued = 0
        old.listener.onMessage(old, old.control("renew"))
        val next = sockets.last()
        next.open()
        old.listener.onMessage(old, next.control("ack"))
        assertTrue(connection.send("new"))
        assertEquals(listOf("new"), next.sent)
        assertEquals(0, listener.failures)
        connection.cancel()
    }
}
