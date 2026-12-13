package io.coollabs.orbit.callkit

import com.facebook.react.bridge.Arguments
import com.facebook.react.bridge.ReactContext
import com.facebook.react.jstasks.HeadlessJsTaskConfig
import com.facebook.react.jstasks.HeadlessJsTaskContext
import com.google.firebase.messaging.FirebaseMessaging
import expo.modules.kotlin.Promise
import expo.modules.kotlin.functions.Queues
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

    AsyncFunction("endCall") { callId: String -> CallCenter.endCall(context, callId) }

    AsyncFunction("playSound") { name: String -> CallSounds.play(context, name) }.runOnQueue(Queues.MAIN)

    AsyncFunction("startLoop") { name: String, ring: Boolean -> CallSounds.startLoop(context, name, ring) }.runOnQueue(Queues.MAIN)

    AsyncFunction("stopLoop") { promise: Promise ->
      CallSounds.stopLoop()
      promise.resolve(null)
    }.runOnQueue(Queues.MAIN)

    // React Native stops JavaScript's timers while no activity is resumed (the screen is locked, another app is open),
    // unless a headless task runs: without one a call loses its heartbeat and the server drops this phone.
    AsyncFunction("keepRunning") { task: String ->
      (appContext.reactContext as? ReactContext)?.let { react ->
        HeadlessJsTaskContext.getInstance(react).startTask(HeadlessJsTaskConfig(task, Arguments.createMap(), 0, true))
      }
      Unit
    }.runOnQueue(Queues.MAIN)
  }
}
