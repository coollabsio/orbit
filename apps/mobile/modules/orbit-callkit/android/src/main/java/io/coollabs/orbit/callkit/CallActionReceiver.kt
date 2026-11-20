package io.coollabs.orbit.callkit

import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

/** Decline and Hang up from the call notifications (they open nothing). */
class CallActionReceiver : BroadcastReceiver() {
  override fun onReceive(context: Context, intent: Intent) {
    val callId = intent.getStringExtra(CallCenter.EXTRA_CALL_ID) ?: return
    when (intent.action) {
      DECLINE -> CallCenter.decline(context.applicationContext, callId)
      HANG_UP -> CallCenter.hangUp(context.applicationContext, callId)
    }
  }

  companion object {
    private const val DECLINE = "io.coollabs.orbit.callkit.DECLINE"
    private const val HANG_UP = "io.coollabs.orbit.callkit.HANG_UP"

    private fun intent(context: Context, action: String, callId: String) = PendingIntent.getBroadcast(
      context, (action + callId).hashCode(),
      Intent(context, CallActionReceiver::class.java).setAction(action).putExtra(CallCenter.EXTRA_CALL_ID, callId),
      PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
    )

    fun decline(context: Context, callId: String): PendingIntent = intent(context, DECLINE, callId)

    fun hangUp(context: Context, callId: String): PendingIntent = intent(context, HANG_UP, callId)
  }
}
