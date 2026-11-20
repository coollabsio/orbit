package io.coollabs.orbit.callkit

import android.app.Activity
import android.os.Build
import com.google.firebase.messaging.FirebaseMessaging
import expo.modules.kotlin.Promise
import expo.modules.kotlin.modules.Module
import expo.modules.kotlin.modules.ModuleDefinition

/** The JavaScript side of [CallCenter]: the same functions and events as the iOS module. */
class OrbitCallKitModule : Module() {
  private val context get() = requireNotNull(appContext.reactContext).applicationContext

  override fun definition() = ModuleDefinition {
    Name("OrbitCallKit")

    Events("token", "ring", "answer", "end", "hold", "reset")

    OnCreate { CallCenter.channels(context) }

    // Events wait in CallCenter until JavaScript listens (a call answered before the app finished loading).
    OnStartObserving { CallCenter.listen { name, body -> sendEvent(name, body) } }

    OnStopObserving { CallCenter.listen(null) }

    // The app opened for an answered call: it shows over the lock screen while the call lasts.
    OnActivityEntersForeground { appContext.currentActivity?.let { it.runOnUiThread { showOverLockScreen(it) } } }

    OnNewIntent { intent ->
      if (intent.hasExtra(CallCenter.EXTRA_CALL_ID)) {
        appContext.currentActivity?.let { activity -> activity.runOnUiThread { lockScreen(activity, true) } }
      }
    }

    AsyncFunction("voipToken") { promise: Promise ->
      FirebaseMessaging.getInstance().token.addOnCompleteListener { task ->
        promise.resolve(if (task.isSuccessful) task.result else null)
      }
    }

    AsyncFunction("startCall") { callId: String, title: String, video: Boolean ->
      CallCenter.startCall(context, callId, title, video)
    }

    AsyncFunction("reportConnected") { callId: String -> CallCenter.reportConnected(callId) }

    // Android has no system mute button for an app's own calls: the app's mute stays the one.
    AsyncFunction("setMuted") { _: String, _: Boolean -> }

    AsyncFunction("endCall") { callId: String ->
      CallCenter.endCall(context, callId)
      appContext.currentActivity?.let { activity -> activity.runOnUiThread { lockScreen(activity, false) } }
    }
  }

  private fun showOverLockScreen(activity: Activity) {
    if (activity.intent?.hasExtra(CallCenter.EXTRA_CALL_ID) == true) {
      lockScreen(activity, true)
      activity.intent?.removeExtra(CallCenter.EXTRA_CALL_ID)
    }
  }

  private fun lockScreen(activity: Activity, show: Boolean) {
    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O_MR1) {
      activity.setShowWhenLocked(show)
      activity.setTurnScreenOn(show)
    }
  }
}
