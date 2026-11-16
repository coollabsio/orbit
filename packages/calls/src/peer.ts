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
  /** Called instead of an ICE restart when the connection fails (the SFU link makes a new connection). */
  onFailed?: () => void;
};

export type PeerLink = {
  receive(kind: "description" | "candidate", payload: string): Promise<void>;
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

  pc.onnegotiationneeded = () => {
    void enqueue(async () => {
      if (pc.signalingState !== "stable" || closed) return;
      try {
        makingOffer = true;
        const offer = await pc.createOffer();
        await pc.setLocalDescription({
          type: offer.type,
          sdp: tune(offer.sdp ?? ""),
        });
        sendDescription();
      } catch (error) {
        console.warn("[calls] offer failed", error);
      } finally {
        makingOffer = false;
      }
    });
  };

  pc.onicecandidate = (event) => {
    if (event.candidate) send("candidate", JSON.stringify(event.candidate));
  };

  const recover = () => (options.onFailed ? options.onFailed() : pc.restartIce());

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
      return enqueue(() => apply(kind, payload));
    },
    close() {
      closed = true;
      if (restartTimer) clearTimeout(restartTimer);
      pc.onnegotiationneeded = null;
      pc.onicecandidate = null;
      pc.oniceconnectionstatechange = null;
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
    const readyForOffer =
      !makingOffer && (pc.signalingState === "stable" || settingRemoteAnswer);
    const collision = type === "offer" && !readyForOffer;
    ignoreOffer = !polite && collision;
    if (ignoreOffer) return;
    if (collision) await pc.setLocalDescription({ type: "rollback" });
    // Before the remote description: its tracks arrive (`ontrack`) while it is set.
    options.onDescribed?.(fields);
    settingRemoteAnswer = type === "answer";
    await pc.setRemoteDescription({ type, sdp });
    settingRemoteAnswer = false;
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
