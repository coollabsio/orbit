import AVFoundation
import CallKit
import Foundation
import PushKit

/// Orbit's calls in CallKit, and the VoIP pushes that ring them.
///
/// Apple's rule: each VoIP push must report a call to CallKit before its completion handler returns, or iOS ends the
/// app and, after a few times, stops waking it for VoIP pushes. So every push reports something: a new ring, the same
/// call again (CallKit refuses a known id without showing anything), or a call that ends at once.
///
/// State lives on the main queue (PushKit and the provider deliver there; the module's functions run there).
final class CallCenter: NSObject, CXProviderDelegate, PKPushRegistryDelegate {
  static let shared = CallCenter()

  private enum State {
    case ringing
    case answering
    case active
    case ended
  }

  private struct Known {
    var payload: [String: Any]
    var state: State
  }

  /// How long JavaScript has to join an answered call before the answer fails.
  private static let answerTimeout: TimeInterval = 10

  private let provider: CXProvider
  private let controller = CXCallController()
  private var registry: PKPushRegistry?
  private(set) var token: String?
  private var calls: [UUID: Known] = [:]
  private var answers: [UUID: CXAnswerCallAction] = [:]
  /// Calls the app ended itself: their end action tells JavaScript nothing.
  private var endedByApp: Set<UUID> = []
  private var emit: ((String, [String: Any]) -> Void)?
  private var waiting: [(String, [String: Any])] = []

  private override init() {
    let configuration = CXProviderConfiguration()
    configuration.supportsVideo = true
    configuration.maximumCallGroups = 1
    configuration.maximumCallsPerCallGroup = 1
    configuration.includesCallsInRecents = true
    configuration.supportedHandleTypes = [.generic]
    provider = CXProvider(configuration: configuration)
    super.init()
    provider.setDelegate(self, queue: nil)
  }

  // MARK: JavaScript

  /// Events go to `emit`; without a listener they wait, and go when one comes.
  func listen(_ emit: ((String, [String: Any]) -> Void)?) {
    self.emit = emit
    guard let emit else { return }
    let waiting = self.waiting
    self.waiting = []
    for (name, body) in waiting { emit(name, body) }
  }

  private func send(_ name: String, _ body: [String: Any]) {
    if let emit { emit(name, body) } else { waiting.append((name, body)) }
  }

  func registerPushes() {
    guard registry == nil else { return }
    let registry = PKPushRegistry(queue: .main)
    registry.delegate = self
    registry.desiredPushTypes = [.voIP]
    self.registry = registry
  }

  /// A call the app starts or joins (not one answered here): CallKit keeps its audio going in the background.
  func startCall(_ callId: String, title: String, video: Bool) {
    guard let uuid = UUID(uuidString: callId), calls[uuid] == nil else { return }
    calls[uuid] = Known(payload: [:], state: .active)
    let action = CXStartCallAction(call: uuid, handle: CXHandle(type: .generic, value: title))
    action.isVideo = video
    controller.request(CXTransaction(action: action)) { [weak self] error in
      DispatchQueue.main.async {
        guard let self else { return }
        if error != nil {
          self.calls[uuid] = nil
          return
        }
        let update = CXCallUpdate()
        update.localizedCallerName = title
        update.hasVideo = video
        self.provider.reportCall(with: uuid, updated: update)
      }
    }
  }

  func reportConnected(_ callId: String) {
    guard let uuid = UUID(uuidString: callId), calls[uuid]?.payload.isEmpty == true else { return }
    provider.reportOutgoingCall(with: uuid, connectedAt: nil)
  }

  /// JavaScript joined the answered call (`ok`) or could not.
  func fulfilAnswer(_ callId: String, ok: Bool) {
    guard let uuid = UUID(uuidString: callId), let action = answers.removeValue(forKey: uuid) else { return }
    if ok {
      calls[uuid]?.state = .active
      action.fulfill()
    } else {
      calls[uuid]?.state = .ended
      action.fail()
      provider.reportCall(with: uuid, endedAt: nil, reason: .failed)
    }
  }

  func setMuted(_ callId: String, muted: Bool) {
    guard let uuid = UUID(uuidString: callId), calls[uuid] != nil else { return }
    controller.request(CXTransaction(action: CXSetMutedCallAction(call: uuid, muted: muted))) { _ in }
  }

  /// The app left the call: CallKit ends it too.
  func endCall(_ callId: String) {
    guard let uuid = UUID(uuidString: callId), let known = calls[uuid], known.state != .ended else { return }
    endedByApp.insert(uuid)
    controller.request(CXTransaction(action: CXEndCallAction(call: uuid))) { [weak self] error in
      guard error != nil else { return }
      DispatchQueue.main.async {
        self?.provider.reportCall(with: uuid, endedAt: nil, reason: .remoteEnded)
        self?.calls[uuid]?.state = .ended
      }
    }
  }

  // MARK: PushKit

  func pushRegistry(_ registry: PKPushRegistry, didUpdate credentials: PKPushCredentials, for type: PKPushType) {
    let token = credentials.token.map { String(format: "%02x", $0) }.joined()
    self.token = token
    send("token", ["token": token])
  }

  func pushRegistry(_ registry: PKPushRegistry, didInvalidatePushTokenFor type: PKPushType) {
    token = nil
  }

  func pushRegistry(
    _ registry: PKPushRegistry,
    didReceiveIncomingPushWith payload: PKPushPayload,
    for type: PKPushType,
    completion: @escaping () -> Void
  ) {
    let orbit = payload.dictionaryPayload["orbit"] as? [String: Any] ?? [:]
    let kind = orbit["kind"] as? String
    let uuid = (orbit["call_id"] as? String).flatMap(UUID.init(uuidString:))

    // A call this phone knows (ringing, answered or in it): report the same id again, which shows nothing; an end
    // stops the ring.
    if let uuid, let known = calls[uuid], known.state != .ended {
      provider.reportNewIncomingCall(with: uuid, update: CXCallUpdate()) { [weak self] _ in
        DispatchQueue.main.async {
          if kind == "end", known.state == .ringing {
            self?.provider.reportCall(with: uuid, endedAt: nil, reason: .remoteEnded)
            self?.calls[uuid]?.state = .ended
          }
          completion()
        }
      }
      return
    }

    let ringUntil = (orbit["ring_until"] as? NSNumber)?.doubleValue ?? 0
    if kind == "ring", let uuid, calls[uuid] == nil, ringUntil > Date().timeIntervalSince1970 * 1000 {
      ring(uuid, orbit, until: ringUntil, completion: completion)
      return
    }

    // Nothing to show (the end of a ring this phone never had, a late or repeated ring): a call that ends at once.
    let nothing = UUID()
    provider.reportNewIncomingCall(with: nothing, update: CXCallUpdate()) { [weak self] _ in
      DispatchQueue.main.async {
        self?.provider.reportCall(with: nothing, endedAt: nil, reason: .remoteEnded)
        completion()
      }
    }
  }

  private func ring(_ uuid: UUID, _ orbit: [String: Any], until ringUntil: Double, completion: @escaping () -> Void) {
    let update = CXCallUpdate()
    let caller = orbit["caller"] as? String ?? "Orbit"
    update.remoteHandle = CXHandle(type: .generic, value: caller)
    update.localizedCallerName = orbit["title"] as? String ?? caller
    update.hasVideo = orbit["video"] as? Bool ?? false
    update.supportsHolding = true
    update.supportsGrouping = false
    update.supportsUngrouping = false
    update.supportsDTMF = false
    calls[uuid] = Known(payload: orbit, state: .ringing)
    provider.reportNewIncomingCall(with: uuid, update: update) { [weak self] error in
      DispatchQueue.main.async {
        if error != nil { self?.calls[uuid] = nil }
        completion()
      }
    }
    // The ring stops by itself, also when its end push never comes.
    let left = max(0, ringUntil / 1000 - Date().timeIntervalSince1970)
    DispatchQueue.main.asyncAfter(deadline: .now() + left) { [weak self] in
      guard let self, self.calls[uuid]?.state == .ringing else { return }
      self.provider.reportCall(with: uuid, endedAt: nil, reason: .unanswered)
      self.calls[uuid]?.state = .ended
    }
  }

  // MARK: CXProviderDelegate

  func providerDidReset(_ provider: CXProvider) {
    for uuid in calls.keys { calls[uuid]?.state = .ended }
    for action in answers.values { action.fail() }
    answers = [:]
    send("reset", [:])
  }

  func provider(_ provider: CXProvider, perform action: CXAnswerCallAction) {
    guard let known = calls[action.callUUID], known.state == .ringing else {
      action.fail()
      return
    }
    configureAudio()
    calls[action.callUUID]?.state = .answering
    answers[action.callUUID] = action
    send("answer", ["callId": action.callUUID.uuidString.lowercased(), "payload": known.payload])
    let uuid = action.callUUID
    DispatchQueue.main.asyncAfter(deadline: .now() + Self.answerTimeout) { [weak self] in
      self?.fulfilAnswer(uuid.uuidString, ok: false)
    }
  }

  func provider(_ provider: CXProvider, perform action: CXStartCallAction) {
    configureAudio()
    provider.reportOutgoingCall(with: action.callUUID, startedConnectingAt: nil)
    action.fulfill()
  }

  func provider(_ provider: CXProvider, perform action: CXEndCallAction) {
    let uuid = action.callUUID
    let known = calls[uuid]
    calls[uuid]?.state = .ended
    // Hung up while the answer was still joining: the answer fails, and JavaScript leaves (below).
    answers.removeValue(forKey: uuid)?.fail()
    if endedByApp.remove(uuid) != nil {
      action.fulfill()
      return
    }
    var body: [String: Any] = ["callId": uuid.uuidString.lowercased()]
    if let payload = known?.payload, !payload.isEmpty { body["payload"] = payload }
    send("end", body)
    action.fulfill()
  }

  func provider(_ provider: CXProvider, perform action: CXSetMutedCallAction) {
    send("mute", ["callId": action.callUUID.uuidString.lowercased(), "muted": action.isMuted])
    action.fulfill()
  }

  func provider(_ provider: CXProvider, perform action: CXSetHeldCallAction) {
    send("hold", ["callId": action.callUUID.uuidString.lowercased(), "held": action.isOnHold])
    action.fulfill()
  }

  func provider(_ provider: CXProvider, didActivate audioSession: AVAudioSession) {
    webRTCAudio("audioSessionDidActivate:", audioSession)
    send("audio", ["active": true])
  }

  func provider(_ provider: CXProvider, didDeactivate audioSession: AVAudioSession) {
    webRTCAudio("audioSessionDidDeactivate:", audioSession)
    send("audio", ["active": false])
  }

  // MARK: Audio

  /// CallKit activates the session it is given; it must be set for a voice call first.
  private func configureAudio() {
    let session = AVAudioSession.sharedInstance()
    try? session.setCategory(.playAndRecord, mode: .voiceChat, options: [.allowBluetooth, .allowBluetoothA2DP])
  }

  /// Tells react-native-webrtc's `RTCAudioSession` that CallKit turned the audio session on or off. It is looked up
  /// at run time, so this module needs no link to the WebRTC framework.
  private func webRTCAudio(_ selector: String, _ session: AVAudioSession) {
    guard
      let type = NSClassFromString("RTCAudioSession"),
      let shared = (type as AnyObject).perform(NSSelectorFromString("sharedInstance"))?.takeUnretainedValue() as? NSObject
    else { return }
    let selector = NSSelectorFromString(selector)
    if shared.responds(to: selector) { shared.perform(selector, with: session) }
  }
}
