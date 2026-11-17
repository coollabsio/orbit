import ExpoModulesCore

/// Registers for VoIP pushes at launch, before any JavaScript runs: a push to an app that was not running wakes it,
/// and CallKit must hear of the call at once.
public class OrbitCallKitAppDelegate: ExpoAppDelegateSubscriber {
  public func application(
    _ application: UIApplication,
    didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]? = nil
  ) -> Bool {
    CallCenter.shared.registerPushes()
    return true
  }
}
