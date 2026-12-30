/**
 * One connection between two devices of a call, negotiated with the W3C "perfect negotiation" pattern: either side
 * may change its tracks at any time; when both offer at once, the polite side rolls its offer back and answers.
 * https://www.w3.org/TR/webrtc/#perfect-negotiation-example
 */

/** A failed or long-disconnected connection restarts ICE after this. */
const DISCONNECTED_RESTART_MS = 10_000;

export type PeerLinkOptions = {
  pc: RTCPeerConnection;
  polite: boolean;
  send: (kind: "description" | "candidate", payload: string) => void;
  /** Changes each local description before it is set (Opus settings). */
  tune?: (sdp: string) => string;
  /** Extra fields that travel with each description (which stream is the screen). */
  describe?: () => Record<string, unknown>;
  /** The extra fields of a remote description. */
  onDescribed?: (fields: Record<string, unknown>) => void;
  /**
   * Whether a transceiver does not do what it should. `negotiationneeded` does not always say so: it stays quiet for a
   * transceiver whose last offer came from the other side as `inactive` (the SFU offers a paused one so).
   */
  needsOffer?: () => boolean;
  /** Called instead of an ICE restart when the connection fails (the SFU link makes a new connection). */
  onFailed?: () => void;
};

export type PeerLink = {
  receive(kind: "description" | "candidate", payload: string): Promise<void>;
  /** Tracks changed: offers them if `needsOffer` says so (after the negotiation that runs now, if there is one). */
  negotiate(): void;
  /** Sends an offer again that got no answer for `afterMs` (it, or its answer, was lost). */
  resendStale(afterMs: number): void;
  close(): void;
};

export function createPeerLink(options: PeerLinkOptions): PeerLink {
  const { pc, polite, send } = options;
  const tune = options.tune ?? ((sdp: string) => sdp);
  let makingOffer = false;
  let ignoreOffer = false;
  let settingRemoteAnswer = false;
  let pending: RTCIceCandidateInit[] = [];
  let restartTimer: ReturnType<typeof setTimeout> | null = null;
  let closed = false;
  /** When the offer that waits for its answer went out. */
  let offeredAt: number | null = null;
  /** Tracks changed while an offer waited for its answer: look again after it. */
  let lookAgain = false;

  const sendDescription = () => {
    const local = pc.localDescription;
    if (!local) return;
    send(
      "description",
      JSON.stringify({
        type: local.type,
        sdp: local.sdp,
        ...options.describe?.(),
      }),
    );
  };

  // One operation at a time: an offer of ours and a description from the other side never interleave between
  // createOffer and setLocalDescription (the munged SDP needs both).
  let operations: Promise<void> = Promise.resolve();
  const enqueue = (operation: () => Promise<void>) => {
    const next = operations.then(operation);
    operations = next.catch(() => {});
    return next;
  };

  const offer = () =>
    enqueue(async () => {
      if (pc.signalingState !== "stable" || closed) return;
      try {
        makingOffer = true;
        const made = await pc.createOffer();
        await pc.setLocalDescription({
          type: made.type,
          sdp: tune(made.sdp ?? ""),
        });
        offeredAt = Date.now();
        sendDescription();
      } catch (error) {
        console.warn("[calls] offer failed", error);
      } finally {
        makingOffer = false;
      }
    });
  pc.onnegotiationneeded = () => void offer();

  const offerIfNeeded = () => {
    if (closed || !options.needsOffer?.()) return;
    if (pc.signalingState === "stable" && !makingOffer) void offer();
    else lookAgain = true;
  };

  pc.onicecandidate = (event) => {
    if (event.candidate) send("candidate", JSON.stringify(event.candidate));
  };

  const recover = () => (options.onFailed ? options.onFailed() : pc.restartIce());

  // The DTLS side can fail while ICE stays up.
  pc.onconnectionstatechange = () => {
    if (!closed && pc.connectionState === "failed" && pc.iceConnectionState !== "failed") recover();
  };

  pc.oniceconnectionstatechange = () => {
    const state = pc.iceConnectionState;
    if (state === "failed") {
      recover();
    } else if (state === "disconnected") {
      restartTimer ??= setTimeout(() => {
        restartTimer = null;
        if (!closed && pc.iceConnectionState === "disconnected") recover();
      }, DISCONNECTED_RESTART_MS);
    } else if (restartTimer) {
      clearTimeout(restartTimer);
      restartTimer = null;
    }
  };

  const flush = async () => {
    const waiting = pending;
    pending = [];
    for (const candidate of waiting)
      await pc.addIceCandidate(candidate).catch(() => {});
  };

  return {
    receive(kind, payload) {
      return enqueue(() => apply(kind, payload)).then(() => {
        if (kind !== "description" || pc.signalingState !== "stable") return;
        // After an answer only if something changed since our offer: one that the other side refuses is not repeated.
        const answered = (JSON.parse(payload) as { type: string }).type === "answer";
        if (answered && !lookAgain) return;
        lookAgain = false;
        offerIfNeeded();
      });
    },
    negotiate() {
      // After the operations that wait now.
      void enqueue(async () => {}).then(offerIfNeeded);
    },
    resendStale(afterMs) {
      if (closed || pc.signalingState !== "have-local-offer") return;
      if (offeredAt === null || Date.now() - offeredAt < afterMs) return;
      offeredAt = Date.now();
      sendDescription();
    },
    close() {
      closed = true;
      if (restartTimer) clearTimeout(restartTimer);
      pc.onnegotiationneeded = null;
      pc.onicecandidate = null;
      pc.oniceconnectionstatechange = null;
      pc.onconnectionstatechange = null;
      pc.close();
    },
  };

  async function apply(kind: "description" | "candidate", payload: string) {
    if (closed) return;
    if (kind === "candidate") {
      const candidate = JSON.parse(payload) as RTCIceCandidateInit;
      if (!pc.remoteDescription) {
        pending.push(candidate);
        return;
      }
      try {
        await pc.addIceCandidate(candidate);
      } catch (error) {
        if (!ignoreOffer) throw error;
      }
      return;
    }
    const { type, sdp, ...fields } = JSON.parse(payload) as {
      type: "offer" | "answer";
      sdp: string;
    };
    // An answer sent twice, or to an offer that gave way: the negotiation it belongs to is over.
    if (type === "answer" && pc.signalingState !== "have-local-offer") return;
    const readyForOffer =
      !makingOffer && (pc.signalingState === "stable" || settingRemoteAnswer);
    const collision = type === "offer" && !readyForOffer;
    ignoreOffer = !polite && collision;
    if (ignoreOffer) return;
    if (collision) await pc.setLocalDescription({ type: "rollback" });
    // Before the remote description: its tracks arrive (`ontrack`) while it is set.
    options.onDescribed?.(fields);
    settingRemoteAnswer = type === "answer";
    try {
      await pc.setRemoteDescription({ type, sdp });
    } finally {
      settingRemoteAnswer = false;
    }
    await flush();
    if (type === "offer") {
      const answer = await pc.createAnswer();
      await pc.setLocalDescription({
        type: answer.type,
        sdp: tune(answer.sdp ?? ""),
      });
      sendDescription();
    }
  }
}
