package io.coollabs.orbit.callkit

import android.app.Activity
import android.app.KeyguardManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.graphics.Color
import android.graphics.drawable.GradientDrawable
import android.os.Build
import android.os.Bundle
import android.view.Gravity
import android.view.WindowManager
import android.widget.Button
import android.widget.LinearLayout
import android.widget.TextView

/**
 * The incoming call over the lock screen (the full-screen intent of the ring), and the Answer action. Only this screen
 * shows over the lock screen: the app shows the user's chats and workspaces, so answering on a locked phone asks for
 * the unlock first. Plain views: it shows before React Native loads.
 */
class IncomingCallActivity : Activity() {
  private var callId: String? = null
  /** Answer came with the intent: it runs once the activity is visible, which the unlock prompt needs. */
  private var answerOnResume = false

  override fun onCreate(savedInstanceState: Bundle?) {
    super.onCreate(savedInstanceState)
    showOverLockScreen()
    handle(intent)
  }

  override fun onNewIntent(intent: Intent) {
    super.onNewIntent(intent)
    handle(intent)
  }

  override fun onResume() {
    super.onResume()
    if (!answerOnResume) return
    answerOnResume = false
    callId?.let { answer(it) }
  }

  override fun onDestroy() {
    if (CallCenter.onRingEnded === closer) CallCenter.onRingEnded = null
    super.onDestroy()
  }

  private val closer: (String) -> Unit = { ended -> if (ended == callId) finish() }

  private fun handle(intent: Intent) {
    val id = intent.getStringExtra(CallCenter.EXTRA_CALL_ID) ?: return finish()
    callId = id
    answerOnResume = intent.action == ANSWER && locked()
    if (intent.action == ANSWER && !answerOnResume) return answerNow(id)
    val payload = CallCenter.payloadOf(id) ?: return finish()
    CallCenter.onRingEnded = closer
    setContentView(layout(payload.optString("title", "Orbit"), payload.optBoolean("video"), id))
  }

  private fun locked() = getSystemService(KeyguardManager::class.java).isKeyguardLocked

  /** Answers, after the unlock on a locked phone; the call keeps ringing when the user cancels the unlock. */
  private fun answer(id: String) {
    // Before Android 8 no prompt: the app opens behind the lock screen.
    if (!locked() || Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return answerNow(id)
    getSystemService(KeyguardManager::class.java).requestDismissKeyguard(this, object : KeyguardManager.KeyguardDismissCallback() {
      override fun onDismissSucceeded() = answerNow(id)

      // Not locked any more, or no prompt possible: the app opens behind the lock screen.
      override fun onDismissError() = answerNow(id)
    })
  }

  private fun answerNow(id: String) {
    CallCenter.answer(applicationContext, id)
    // The unlock can end after the screen went to another call.
    if (callId == id) finish()
  }

  private fun layout(title: String, video: Boolean, id: String): LinearLayout {
    val density = resources.displayMetrics.density
    fun button(label: String, color: Int, onClick: () -> Unit) = Button(this).apply {
      text = label
      setTextColor(Color.WHITE)
      isAllCaps = false
      textSize = 18f
      background = GradientDrawable().apply {
        setColor(color)
        cornerRadius = 32 * density
      }
      setOnClickListener { onClick() }
    }
    return LinearLayout(this).apply {
      orientation = LinearLayout.VERTICAL
      gravity = Gravity.CENTER_HORIZONTAL or Gravity.BOTTOM
      setBackgroundColor(Color.rgb(10, 10, 10))
      setPadding((32 * density).toInt(), 0, (32 * density).toInt(), (64 * density).toInt())
      addView(TextView(context).apply {
        text = title
        setTextColor(Color.WHITE)
        textSize = 28f
        gravity = Gravity.CENTER
      }, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f).apply { topMargin = (160 * density).toInt() })
      addView(TextView(context).apply {
        text = if (video) "Video call · Orbit" else "Voice call · Orbit"
        setTextColor(Color.argb(180, 255, 255, 255))
        textSize = 16f
        gravity = Gravity.CENTER
      })
      val row = LinearLayout(context).apply {
        orientation = LinearLayout.HORIZONTAL
        gravity = Gravity.CENTER
        val size = LinearLayout.LayoutParams(0, (64 * density).toInt(), 1f).apply { setMargins((12 * density).toInt(), 0, (12 * density).toInt(), 0) }
        addView(button("Decline", Color.rgb(239, 68, 68)) {
          CallCenter.decline(applicationContext, id)
          finish()
        }, size)
        addView(button("Answer", Color.rgb(16, 185, 129)) { answer(id) }, size)
      }
      addView(row, LinearLayout.LayoutParams(LinearLayout.LayoutParams.MATCH_PARENT, LinearLayout.LayoutParams.WRAP_CONTENT).apply { topMargin = (48 * density).toInt() })
    }
  }

  private fun showOverLockScreen() {
    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O_MR1) {
      setShowWhenLocked(true)
      setTurnScreenOn(true)
    } else {
      @Suppress("DEPRECATION")
      window.addFlags(WindowManager.LayoutParams.FLAG_SHOW_WHEN_LOCKED or WindowManager.LayoutParams.FLAG_TURN_SCREEN_ON)
    }
    window.addFlags(WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
  }

  companion object {
    private const val ANSWER = "io.coollabs.orbit.callkit.ANSWER"

    /** The notification's Answer: an activity (Android lets only an activity open the app from a notification). */
    fun answer(context: Context, callId: String): PendingIntent = PendingIntent.getActivity(
      context, ("answer$callId").hashCode(),
      Intent(context, IncomingCallActivity::class.java).setAction(ANSWER).putExtra(CallCenter.EXTRA_CALL_ID, callId),
      PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
    )
  }
}
