package io.coollabs.orbit.callkit

import android.content.Context
import android.media.AudioAttributes
import android.media.AudioManager
import android.media.MediaPlayer
import android.util.Log

/**
 * The call sounds: the WAV files of `res/raw` (from `ios/sounds/raw`, rendered from `@orbit/calls/sounds`). A sound
 * of the call plays as call signalling, so it follows the call's audio route (earpiece, speaker, headset); the ring of
 * an incoming call plays as a ringtone, so the ringer volume and silent mode apply to it. Runs on the main thread.
 */
object CallSounds {
  private const val TAG = "OrbitCallKit"
  private var loop: MediaPlayer? = null

  fun play(context: Context, name: String) {
    val player = create(context, name, AudioAttributes.USAGE_VOICE_COMMUNICATION_SIGNALLING) ?: return
    player.setOnCompletionListener { it.release() }
    player.start()
  }

  fun startLoop(context: Context, name: String, ring: Boolean) {
    stopLoop()
    val usage = if (ring) AudioAttributes.USAGE_NOTIFICATION_RINGTONE else AudioAttributes.USAGE_VOICE_COMMUNICATION_SIGNALLING
    val player = create(context, name, usage) ?: return
    player.isLooping = true
    player.start()
    loop = player
  }

  fun stopLoop() {
    loop?.run {
      stop()
      release()
    }
    loop = null
  }

  private fun create(context: Context, name: String, usage: Int): MediaPlayer? {
    val id = context.resources.getIdentifier(name, "raw", context.packageName)
    if (id == 0) {
      Log.w(TAG, "no sound $name")
      return null
    }
    val attributes = AudioAttributes.Builder().setUsage(usage).setContentType(AudioAttributes.CONTENT_TYPE_SONIFICATION).build()
    val session = context.getSystemService(AudioManager::class.java).generateAudioSessionId()
    return MediaPlayer.create(context, id, attributes, session)
  }
}
