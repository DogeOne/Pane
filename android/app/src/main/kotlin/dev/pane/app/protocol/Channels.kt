package dev.pane.app.protocol

import javax.crypto.Mac
import javax.crypto.spec.SecretKeySpec

class Channel(val bucket: Long, val channelId: String) {
    val grantsAuthorization = false
}

object Channels {
    fun window(key: ByteArray, host: String, phone: String, utcEpochSeconds: Long, epochSeconds: Long): List<Channel> {
        require(key.size == 32 && host.matches(deviceIdFormat) && phone.matches(deviceIdFormat))
        require(epochSeconds in 1..9007199254740991L && utcEpochSeconds >= 0)
        val bucket = Math.floorDiv(utcEpochSeconds, epochSeconds)
        require(bucket < 9007199254740991L)
        val mac = Mac.getInstance("HmacSHA256").apply { init(SecretKeySpec(key, "HmacSHA256")) }
        return (maxOf(0, bucket - 1)..bucket + 1).map {
            val input = listOf("pane/v1/channel", host, phone, epochSeconds.toString(), it.toString())
            Channel(it, mac.doFinal(input.joinToString("\u0000").encodeToByteArray()).base64Url())
        }
    }
}
