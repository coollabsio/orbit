import AVFoundation

/// The call sounds: the WAV files of `sounds/raw`, rendered from `@orbit/calls/sounds`.
///
/// During a CallKit call a sound plays in the call's audio session, which only CallKit may turn on: a sound that comes
/// before CallKit turned it on waits for it (a few seconds at most). Outside a call a sound plays as ambient sound (the
/// silent switch silences it, other apps' audio goes on), and a ring as playback, as the system ringtone did.
///
/// Runs on the main queue, as `CallCenter` does.
final class CallSounds: NSObject, AVAudioPlayerDelegate {
  static let shared = CallSounds()

  /// How long a sound waits for the call's audio session before it is dropped.
  private static let waitForAudio: TimeInterval = 3

  /// Sounds that play now: a player that nothing holds stops.
  private var playing: [AVAudioPlayer] = []
  private var loop: AVAudioPlayer?
  private var waiting: [(player: AVAudioPlayer, until: Date)] = []

  func play(_ name: String) {
    guard let player = load(name) else { return }
    player.delegate = self
    // A sound dropped while it waited never finishes: it goes here.
    playing.removeAll { old in !old.isPlaying && !waiting.contains { $0.player === old } }
    playing.append(player)
    start(player, ring: false)
  }

  func startLoop(_ name: String, ring: Bool) {
    stopLoop()
    guard let player = load(name) else { return }
    player.numberOfLoops = -1
    loop = player
    start(player, ring: ring)
  }

  func stopLoop() {
    guard let loop else { return }
    loop.stop()
    waiting.removeAll { $0.player === loop }
    self.loop = nil
  }

  /// CallKit turned the call's audio on: the sounds that waited for it play now.
  func audioActivated() {
    let now = Date()
    let ready = waiting.filter { $0.until > now }.map(\.player)
    waiting = []
    for player in ready { player.play() }
  }

  func audioPlayerDidFinishPlaying(_ player: AVAudioPlayer, successfully flag: Bool) {
    playing.removeAll { $0 === player }
  }

  private func start(_ player: AVAudioPlayer, ring: Bool) {
    let center = CallCenter.shared
    if center.inCall {
      if center.audioActive {
        player.play()
      } else {
        waiting.append((player, Date().addingTimeInterval(Self.waitForAudio)))
      }
      return
    }
    let session = AVAudioSession.sharedInstance()
    try? session.setCategory(ring ? .playback : .ambient)
    try? session.setActive(true)
    player.play()
  }

  private func load(_ name: String) -> AVAudioPlayer? {
    guard let url = Bundle.main.url(forResource: name, withExtension: "wav"),
          let player = try? AVAudioPlayer(contentsOf: url) else { return nil }
    player.prepareToPlay()
    return player
  }
}
