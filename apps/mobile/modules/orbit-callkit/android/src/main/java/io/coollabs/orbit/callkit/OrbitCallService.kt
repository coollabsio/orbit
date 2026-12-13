package io.coollabs.orbit.callkit

import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Build
import android.os.IBinder
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.app.Person
import androidx.core.app.ServiceCompat
import androidx.core.content.ContextCompat

/** Runs while Orbit is in a call: the microphone and the audio go on in the background, with an ongoing notification. */
class OrbitCallService : Service() {
  override fun onBind(intent: Intent?): IBinder? = null

  override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
    val callId = intent?.getStringExtra(CallCenter.EXTRA_CALL_ID) ?: return START_NOT_STICKY
    val title = intent.getStringExtra(TITLE) ?: "Orbit call"
    CallCenter.channels(this)
    val open = packageManager.getLaunchIntentForPackage(packageName)?.let {
      android.app.PendingIntent.getActivity(this, 0, it, android.app.PendingIntent.FLAG_IMMUTABLE)
    }
    val notification = NotificationCompat.Builder(this, CallCenter.CHANNEL_ONGOING)
      .setSmallIcon(applicationInfo.icon)
      .setContentTitle(title)
      .setContentText("Orbit call")
      .setCategory(NotificationCompat.CATEGORY_CALL)
      .setOngoing(true)
      .setContentIntent(open)
      .setStyle(NotificationCompat.CallStyle.forOngoingCall(Person.Builder().setName(title).build(), CallActionReceiver.hangUp(this, callId)))
      .build()
    val types = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
      ServiceInfo.FOREGROUND_SERVICE_TYPE_PHONE_CALL or ServiceInfo.FOREGROUND_SERVICE_TYPE_MICROPHONE
    } else {
      0
    }
    try {
      ServiceCompat.startForeground(this, CallCenter.NOTIFICATION_ONGOING, notification, types)
    } catch (error: Exception) {
      Log.w("OrbitCallKit", "call service not started", error)
      stopSelf()
    }
    return START_NOT_STICKY
  }

  companion object {
    private const val TITLE = "io.coollabs.orbit.callkit.TITLE"
    private var current: String? = null

    fun start(context: Context, callId: String, title: String) {
      current = callId
      val intent = Intent(context, OrbitCallService::class.java)
        .putExtra(CallCenter.EXTRA_CALL_ID, callId)
        .putExtra(TITLE, title)
      try {
        ContextCompat.startForegroundService(context, intent)
      } catch (error: Exception) {
        Log.w("OrbitCallKit", "call service not started", error)
      }
    }

    /** Stops the service when `callId` is the call it runs for. */
    fun stop(context: Context, callId: String) {
      if (current != callId) return
      current = null
      // Stopping the service removes its notification.
      context.stopService(Intent(context, OrbitCallService::class.java))
    }
  }
}
