package io.coollabs.orbit.callkit

import com.google.firebase.messaging.RemoteMessage
import expo.modules.notifications.service.ExpoFirebaseMessagingService

/**
 * The app's FCM service. A call push (`orbit_call` data) rings here, before any JavaScript runs; every other message
 * goes to expo-notifications as before.
 */
class OrbitCallMessagingService : ExpoFirebaseMessagingService() {
  override fun onMessageReceived(remoteMessage: RemoteMessage) {
    val call = remoteMessage.data["orbit_call"]
    if (call != null) {
      CallCenter.push(applicationContext, call)
      return
    }
    super.onMessageReceived(remoteMessage)
  }

  override fun onNewToken(token: String) {
    super.onNewToken(token)
    CallCenter.send("token", mapOf("token" to token))
  }
}
