import ExpoModulesCore

/// The JavaScript side of `CallCenter`. Every function runs on the main queue, where `CallCenter` keeps its state, so
/// each is async for JavaScript.
public class OrbitCallKitModule: Module {
  public func definition() -> ModuleDefinition {
    Name("OrbitCallKit")

    Events("token", "ring", "answer", "end", "mute", "hold", "audio", "reset")

    OnCreate {
      DispatchQueue.main.async { CallCenter.shared.registerPushes() }
    }

    // Events wait in `CallCenter` until JavaScript listens (a call answered before the app finished loading).
    OnStartObserving {
      DispatchQueue.main.async {
        CallCenter.shared.listen { [weak self] name, body in self?.sendEvent(name, body.mapValues { Optional($0) }) }
      }
    }

    OnStopObserving {
      DispatchQueue.main.async { CallCenter.shared.listen(nil) }
    }

    AsyncFunction("voipToken") { () -> String? in
      CallCenter.shared.token
    }.runOnQueue(.main)

    AsyncFunction("startCall") { (callId: String, title: String, video: Bool) in
      CallCenter.shared.startCall(callId, title: title, video: video)
    }.runOnQueue(.main)

    AsyncFunction("reportConnected") { (callId: String) in
      CallCenter.shared.reportConnected(callId)
    }.runOnQueue(.main)

    AsyncFunction("setMuted") { (callId: String, muted: Bool) in
      CallCenter.shared.setMuted(callId, muted: muted)
    }.runOnQueue(.main)

    AsyncFunction("endCall") { (callId: String) in
      CallCenter.shared.endCall(callId)
    }.runOnQueue(.main)

    AsyncFunction("playSound") { (name: String) in
      CallSounds.shared.play(name)
    }.runOnQueue(.main)

    AsyncFunction("startLoop") { (name: String, ring: Bool) in
      CallSounds.shared.startLoop(name, ring: ring)
    }.runOnQueue(.main)

    AsyncFunction("stopLoop") { () in
      CallSounds.shared.stopLoop()
    }.runOnQueue(.main)
  }
}
