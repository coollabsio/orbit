package io.coollabs.orbit.callkit

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.media.AudioAttributes
import android.net.Uri
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.telecom.DisconnectCause
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.app.Person
import androidx.core.telecom.CallAttributesCompat
import androidx.core.telecom.CallControlResult
import androidx.core.telecom.CallsManager
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.launch
import org.json.JSONObject
import java.net.HttpURLConnection
import java.net.URL
import java.util.concurrent.Executors

/**
 * Orbit's calls in Android's telecom service (Jetpack Core-Telecom), the incoming-call notification, and the events
 * for JavaScript. A ring comes from an FCM data message ([OrbitCallMessagingService]) before any JavaScript runs.
 *
 * State lives on the main thread: the FCM service, the receiver, the activities and the module post to it.
 */
object CallCenter {
  private const val TAG = "OrbitCallKit"
  /** The ring's channel. A channel's sound cannot change: Orbit's own ring came with a new one. */
  const val CHANNEL_RING = "calls-ring"
  private const val OLD_CHANNEL_RING = "calls"
  const val CHANNEL_ONGOING = "calls-ongoing"
  const val NOTIFICATION_RING = 4301
  const val NOTIFICATION_ONGOING = 4302
  const val EXTRA_CALL_ID = "io.coollabs.orbit.callkit.CALL_ID"

  private enum class State { RINGING, ACTIVE, ENDED }

  private sealed class Action {
    data class Answer(val video: Boolean) : Action()
    data class Disconnect(val cause: Int) : Action()
    object SetActive : Action()
  }

  private class Known(
    val payload: JSONObject,
    var state: State,
    val incoming: Boolean,
    val actions: Channel<Action> = Channel(Channel.UNLIMITED),
  )

  private val main = Handler(Looper.getMainLooper())
  private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main)
  private val io = Executors.newSingleThreadExecutor()
  private val calls = mutableMapOf<String, Known>()
  private var registered = false
  private var emit: ((String, Map<String, Any?>) -> Unit)? = null
  private val waiting = mutableListOf<Pair<String, Map<String, Any?>>>()
  /** Called when the incoming call ends, so its screen closes. */
  var onRingEnded: ((String) -> Unit)? = null

  // JavaScript

  /** Events go to `emit`; without a listener they wait, and go when one comes. */
  fun listen(next: ((String, Map<String, Any?>) -> Unit)?) = main.post {
    emit = next
    if (next != null) {
      val events = waiting.toList()
      waiting.clear()
      events.forEach { (name, body) -> next(name, body) }
    }
  }

  fun send(name: String, body: Map<String, Any?>) = main.post {
    emit?.invoke(name, body) ?: waiting.add(name to body)
  }

  // The telecom service

  private fun manager(context: Context): CallsManager {
    val manager = CallsManager(context.applicationContext)
    if (!registered) {
      manager.registerAppWithTelecom(CallsManager.CAPABILITY_BASELINE or CallsManager.CAPABILITY_SUPPORTS_VIDEO_CALLING)
      registered = true
    }
    return manager
  }

  /** Adds a call to the telecom service; its actions run in order until it is disconnected. */
  private fun addCall(context: Context, callId: String, title: String, video: Boolean, incoming: Boolean, known: Known) {
    val attributes = CallAttributesCompat(
      displayName = title,
      address = Uri.parse("orbit:$callId"),
      direction = if (incoming) CallAttributesCompat.DIRECTION_INCOMING else CallAttributesCompat.DIRECTION_OUTGOING,
      callType = if (video) CallAttributesCompat.CALL_TYPE_VIDEO_CALL else CallAttributesCompat.CALL_TYPE_AUDIO_CALL,
      callCapabilities = CallAttributesCompat.SUPPORTS_SET_INACTIVE,
    )
    scope.launch {
      try {
        manager(context).addCall(
          attributes,
          onAnswer = { _ -> answered(context, callId) },
          onDisconnect = { _ -> disconnected(context, callId, fromSystem = true) },
          onSetActive = { send("hold", mapOf("callId" to callId, "held" to false)) },
          onSetInactive = { send("hold", mapOf("callId" to callId, "held" to true)) },
        ) {
          // The block itself does not suspend; its scope lasts as long as the call.
          launch {
            for (action in known.actions) {
              when (action) {
                is Action.Answer -> {
                  val type = if (action.video) CallAttributesCompat.CALL_TYPE_VIDEO_CALL else CallAttributesCompat.CALL_TYPE_AUDIO_CALL
                  if (answer(type) !is CallControlResult.Success) Log.w(TAG, "the telecom service refused the answer")
                }
                is Action.SetActive -> setActive()
                is Action.Disconnect -> {
                  disconnect(DisconnectCause(action.cause))
                  break
                }
              }
            }
          }
        }
      } catch (error: Exception) {
        // No telecom call (an old phone, the service refused it): the ring notification and the app still work.
        Log.w(TAG, "telecom call not added", error)
      }
    }
  }

  // Rings

  /** A ring or its end, from an FCM data message (`orbit_call`). */
  fun push(context: Context, data: String) = main.post {
    val payload = try { JSONObject(data) } catch (_: Exception) { return@post }
    val callId = payload.optString("call_id").ifEmpty { return@post }
    when (payload.optString("kind")) {
      "ring" -> ring(context, callId, payload)
      "end" -> remoteEnd(context, callId, payload.optString("reason"))
    }
  }

  private fun ring(context: Context, callId: String, payload: JSONObject) {
    val until = payload.optLong("ring_until")
    if (calls.containsKey(callId) || until <= System.currentTimeMillis()) return
    val known = Known(payload, State.RINGING, incoming = true)
    calls[callId] = known
    val title = payload.optString("title").ifEmpty { payload.optString("caller", "Orbit") }
    addCall(context, callId, title, payload.optBoolean("video"), incoming = true, known = known)
    showRing(context, callId, title, payload.optBoolean("video"))
    send("ring", mapOf("callId" to callId))
    main.postDelayed({
      if (calls[callId]?.state == State.RINGING) end(context, callId, DisconnectCause.MISSED)
    }, until - System.currentTimeMillis())
  }

  private fun remoteEnd(context: Context, callId: String, reason: String) {
    if (calls[callId]?.state != State.RINGING) return
    end(context, callId, when (reason) {
      "answered" -> DisconnectCause.ANSWERED_ELSEWHERE
      "declined" -> DisconnectCause.REJECTED
      else -> DisconnectCause.REMOTE
    })
  }

  /**
   * Answered on this phone (the notification, its screen, a headset): the app opens and joins. It never shows over the
   * lock screen.
   */
  fun answer(context: Context, callId: String) = main.post {
    val known = calls[callId] ?: return@post
    if (known.state != State.RINGING) return@post
    known.actions.trySend(Action.Answer(known.payload.optBoolean("video")))
    answered(context, callId)
  }

  private fun answered(context: Context, callId: String) {
    val known = calls[callId] ?: return
    if (known.state != State.RINGING) return
    known.state = State.ACTIVE
    NotificationManagerCompat.from(context).cancel(callId, NOTIFICATION_RING)
    onRingEnded?.invoke(callId)
    OrbitCallService.start(context, callId, known.payload.optString("title", "Orbit call"))
    send("answer", mapOf("callId" to callId, "payload" to json(known.payload)))
    context.packageManager.getLaunchIntentForPackage(context.packageName)?.let { launch ->
      launch.addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP)
      context.startActivity(launch)
    }
  }

  /** Declined on this phone: the server hears it from here, also when no JavaScript runs. */
  fun decline(context: Context, callId: String) = main.post {
    val known = calls[callId] ?: return@post
    if (known.state != State.RINGING) return@post
    postDecline(known.payload)
    end(context, callId, DisconnectCause.REJECTED)
    send("end", mapOf("callId" to callId, "payload" to json(known.payload)))
  }

  /** Hang up from the ongoing notification. */
  fun hangUp(context: Context, callId: String) = main.post {
    if (calls[callId]?.state != State.ACTIVE) return@post
    end(context, callId, DisconnectCause.LOCAL)
    send("end", mapOf("callId" to callId))
  }

  private fun disconnected(context: Context, callId: String, fromSystem: Boolean) {
    val known = calls[callId] ?: return
    if (known.state == State.ENDED) return
    val wasRinging = known.state == State.RINGING
    finish(context, callId, known)
    if (fromSystem) {
      // Declined or hung up in the system's own call screen (a watch, a car).
      if (wasRinging && known.incoming) postDecline(known.payload)
      send("end", mapOf("callId" to callId, "payload" to json(known.payload)))
    }
  }

  private fun end(context: Context, callId: String, cause: Int) {
    val known = calls[callId] ?: return
    if (known.state == State.ENDED) return
    known.actions.trySend(Action.Disconnect(cause))
    finish(context, callId, known)
  }

  private fun finish(context: Context, callId: String, known: Known) {
    known.state = State.ENDED
    // The call's action loop ends after a disconnect that waits in it.
    known.actions.close()
    NotificationManagerCompat.from(context).cancel(callId, NOTIFICATION_RING)
    onRingEnded?.invoke(callId)
    OrbitCallService.stop(context, callId)
    main.postDelayed({ calls.remove(callId) }, 60_000)
  }

  private fun postDecline(payload: JSONObject) {
    val url = payload.optString("decline_url").ifEmpty { return }
    val body = JSONObject()
      .put("user_id", payload.optString("decline_user"))
      .put("token", payload.optString("decline_token"))
      .toString()
    io.execute {
      try {
        val connection = URL(url).openConnection() as HttpURLConnection
        connection.requestMethod = "POST"
        connection.connectTimeout = 10_000
        connection.readTimeout = 10_000
        connection.doOutput = true
        connection.setRequestProperty("Content-Type", "application/json")
        connection.outputStream.use { it.write(body.toByteArray()) }
        connection.responseCode
        connection.disconnect()
      } catch (error: Exception) {
        Log.w(TAG, "decline not sent", error)
      }
    }
  }

  // Calls the app starts or joins

  fun startCall(context: Context, callId: String, title: String, video: Boolean) = main.post {
    if (calls.containsKey(callId)) return@post
    val known = Known(JSONObject().put("title", title), State.ACTIVE, incoming = false)
    calls[callId] = known
    addCall(context, callId, title, video, incoming = false, known = known)
    OrbitCallService.start(context, callId, title)
  }

  fun reportConnected(callId: String) = main.post {
    calls[callId]?.takeIf { !it.incoming && it.state == State.ACTIVE }?.actions?.trySend(Action.SetActive)
  }

  /** The app left the call. */
  fun endCall(context: Context, callId: String) = main.post { end(context, callId, DisconnectCause.LOCAL) }

  fun payloadOf(callId: String): JSONObject? = calls[callId]?.payload

  // Notifications

  fun channels(context: Context) {
    if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return
    val manager = context.getSystemService(NotificationManager::class.java)
    val ring = NotificationChannel(CHANNEL_RING, "Incoming calls", NotificationManager.IMPORTANCE_HIGH).apply {
      setSound(
        Uri.parse("android.resource://${context.packageName}/${R.raw.call_ring}"),
        AudioAttributes.Builder().setUsage(AudioAttributes.USAGE_NOTIFICATION_RINGTONE).build(),
      )
      enableVibration(true)
      vibrationPattern = longArrayOf(0, 600, 400)
    }
    val ongoing = NotificationChannel(CHANNEL_ONGOING, "Calls in progress", NotificationManager.IMPORTANCE_LOW)
    manager.deleteNotificationChannel(OLD_CHANNEL_RING)
    manager.createNotificationChannels(listOf(ring, ongoing))
  }

  private fun showRing(context: Context, callId: String, title: String, video: Boolean) {
    channels(context)
    val caller = Person.Builder().setName(title).setImportant(true).build()
    val screen = PendingIntent.getActivity(
      context, callId.hashCode(),
      Intent(context, IncomingCallActivity::class.java).putExtra(EXTRA_CALL_ID, callId),
      PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
    )
    val notification = NotificationCompat.Builder(context, CHANNEL_RING)
      .setSmallIcon(context.applicationInfo.icon)
      .setContentTitle(title)
      .setContentText(if (video) "Video call · Orbit" else "Voice call · Orbit")
      .setCategory(NotificationCompat.CATEGORY_CALL)
      .setPriority(NotificationCompat.PRIORITY_MAX)
      .setOngoing(true)
      .setAutoCancel(false)
      .setFullScreenIntent(screen, true)
      .setContentIntent(screen)
      .setTimeoutAfter(maxOf(1L, (calls[callId]?.payload?.optLong("ring_until") ?: 0) - System.currentTimeMillis()))
      .setStyle(NotificationCompat.CallStyle.forIncomingCall(caller, CallActionReceiver.decline(context, callId), IncomingCallActivity.answer(context, callId)))
      .build()
      // The ring is short: it repeats until the call is answered, declined or over.
      .apply { flags = flags or Notification.FLAG_INSISTENT }
    try {
      NotificationManagerCompat.from(context).notify(callId, NOTIFICATION_RING, notification)
    } catch (error: SecurityException) {
      // No notification permission: the app rings itself when it is open.
      Log.w(TAG, "ring not shown", error)
    }
  }

  private fun json(value: JSONObject): Map<String, Any?> =
    value.keys().asSequence().associateWith { key -> value.opt(key).takeUnless { it == JSONObject.NULL } }
}
