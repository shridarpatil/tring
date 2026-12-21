// Headless /rtc client for the pion media plane — the SDK home for the logic
// proven in examples/rtc-test.html (visitor) and examples/rtc-agent.html (agent).
//
// The SFU is the sole offerer: the client sends `answer`/`ice` and receives
// `offer`/`ice` plus peer-* membership events. RtcCall is one call leg (used by a
// visitor AND by an agent who accepted a ring). RtcAgent holds an agent's
// presence socket and produces an RtcCall on accept. Speaks the FROZEN contract
// in rtc-protocol.ts.

import { LocalVideo, type LocalVideoState } from "./video";
import { Emitter } from "./events";
import {
  ClientMsgType,
  ServerMsgType,
  type RtcIceServer,
  type RtcMessage,
} from "./rtc-protocol";

// ── helpers ──────────────────────────────────────────────────────────

/** secureContextOK guards getUserMedia: it needs HTTPS (mobile Safari has no
 *  navigator.mediaDevices on http://). Returns an error message or null. */
function secureContextProblem(): string | null {
  if (typeof window !== "undefined" && !window.isSecureContext) {
    return "Microphone needs HTTPS — load this page over https:// (it won't work over http on mobile).";
  }
  if (!navigator.mediaDevices?.getUserMedia) {
    return "This browser has no microphone access (needs a secure context).";
  }
  return null;
}

/** wsURL turns an http(s) gateway base + token into the /rtc WebSocket URL. */
function wsURL(gatewayUrl: string, token: string): string {
  const base = gatewayUrl.replace(/\/$/, "").replace(/^http/, "ws");
  return `${base}/rtc?token=${encodeURIComponent(token)}`;
}

function toRTCIce(servers?: RtcIceServer[]): RTCIceServer[] {
  return (servers ?? []).map((s) => ({
    urls: s.urls,
    username: s.username,
    credential: s.credential,
  }));
}

// ── RtcCall ──────────────────────────────────────────────────────────

export interface RtcCallOpts {
  /** Gateway base URL, e.g. "https://gw.tring.io". */
  gatewayUrl: string;
  /** Room id to join (un-namespaced; the edge namespaces by tenant). */
  room: string;
  /** Auth token: a gateway call token (visitor) or an agent JWT (agent leg). */
  token: string;
  /**
   * Mint a fresh token for each (re)connect. Preferred for an agent leg: the
   * agent JWT lives ~5 minutes while the presence socket stays up for hours, so
   * a token captured at go-online is expired by the time a later call rings and
   * the /rtc join 401s. A visitor's gateway call token is single-use and can't
   * be re-minted client-side — that path keeps using `token`.
   */
  getToken?: () => Promise<string>;
  /** Display name shown to peers. */
  name?: string;
  /** Pin an IVR flow to run in this room (visitor calls). */
  flowId?: string;
  /** Extra ICE servers; the edge also sends its own in `joined`. */
  iceServers?: RTCIceServer[];
  /**
   * Pre-captured mic. Pass this when the mic was acquired earlier in the user
   * gesture (e.g. before a credentials fetch) so iOS Safari grants it; join()
   * then skips its own getUserMedia. Omit to let join() capture the mic.
   */
  mic?: MediaStream;
  /**
   * Keep an externally owned mic alive when this call tears down. The owner
   * must stop its tracks. Default false: both agent and visitor calls release
   * their microphone on teardown so the device's in-use indicator clears.
   */
  keepMic?: boolean;
  /** 0 disables reconnecting; any other value (default) reconnects for up to 28 s after a drop. */
  reconnectAttempts?: number;
}

export type RtcCallEvent =
  | { type: "connecting" }
  | { type: "connected" }
  | { type: "answered" }
  | ({ type: "local-video" } & LocalVideoState)
  | { type: "remote-video"; stream: MediaStream | null }
  | { type: "track"; kind: "audio" | "video"; stream: MediaStream; track: MediaStreamTrack }
  | { type: "peer-joined"; participantId: string; name?: string }
  | { type: "peer-left"; participantId: string }
  | { type: "reconnecting" }
  | { type: "ended"; reason?: string }
  | { type: "supervisor"; present: boolean; mode: string; name: string }
  | { type: "transferring" }
  | { type: "transfer-failed"; reason: string }
  | { type: "error"; error: Error };

// The gateway arms a ~90s read deadline on the call socket each read and drops it
// if no frame arrives. A connected call's media rides RTP, not this socket, so we
// send a no-op `ping` well inside that window to keep the socket (and the call) up.
const CALL_KEEPALIVE_MS = 25_000;

// A dropped call socket is retried for this long, inside the gateway's 30 s
// media grace: past it the gateway has ended the call anyway.
const RECONNECT_WINDOW_MS = 28_000;
// Delay before each rejoin attempt; the last value repeats.
const RECONNECT_DELAYS_MS = [500, 1_000, 2_000, 4_000];

export class RtcCall extends Emitter<RtcCallEvent> {
  private ws: WebSocket | null = null;
  private pc: RTCPeerConnection | null = null;
  private mic: MediaStream | null = null;
  private remoteVideoTrack: MediaStreamTrack | null = null;
  private video = new LocalVideo(
    () => this.pc,
    (publish) => this.send({ type: publish ? ClientMsgType.Publish : ClientMsgType.Unpublish, kind: "video" }),
    (state) => this.emit({ type: "local-video", ...state }),
  );
  private sessionToken = "";
  // This leg's id in the room, from the first `joined`. A rejoin that comes
  // back under another id landed in a new room: the call it belonged to is gone.
  private participantId = "";
  private remoteDescSet = false;
  private pendingIce: RTCIceCandidateInit[] = [];
  private edgeIce: RtcIceServer[] = [];
  private peers = new Set<string>(); // other participants currently in the room
  private audioEls: HTMLAudioElement[] = []; // auto-played remote audio elements
  private closedByUser = false;
  // The token the last socket opened with, reused when getToken fails mid-call.
  private lastToken = "";
  // While the call socket is being re-established: when it dropped (null when
  // no reconnect is running), the next delay's index, and the pending timers.
  private droppedAt: number | null = null;
  private retryIndex = 0;
  private retryTimer: ReturnType<typeof setTimeout> | undefined;
  private giveUpTimer: ReturnType<typeof setTimeout> | undefined;
  // While a transfer rings: the mic state to restore if the call comes back
  // (null = no transfer waiting).
  private micBeforeTransfer: boolean | null = null;
  private keepaliveTimer: ReturnType<typeof setInterval> | undefined;

  constructor(private readonly opts: RtcCallOpts) {
    super();
  }

  /** join captures the mic and connects. Call SYNCHRONOUSLY inside the user
   *  gesture (before any unrelated await) so iOS Safari grants the mic. */
  async join(): Promise<void> {
    try {
      if (this.opts.mic) {
        this.mic = this.opts.mic; // captured earlier in the gesture
      } else {
        const problem = secureContextProblem();
        if (problem) throw new Error(problem);
        try {
          this.mic = await navigator.mediaDevices.getUserMedia({ audio: true });
        } catch (e) {
          throw micError(e);
        }
      }
      // A permission prompt can resolve after hangup/disconnect. Release its
      // late stream immediately instead of leaving an idle microphone active.
      if (this.closedByUser) {
        this.teardown();
        return;
      }
      await this.openSocket();
    } catch (error) {
      this.teardown(); // includes credentials failures after mic capture
      throw error;
    }
  }

  private async openSocket(): Promise<void> {
    this.emit({ type: "connecting" });
    let token: string;
    try {
      token = this.opts.getToken ? await this.opts.getToken() : this.opts.token;
    } catch (error) {
      if (!this.reconnecting()) throw error; // the first join reports it
      if (this.closedByUser) return;
      // A token service blip must not cost a live call: rejoin with the last
      // token, which the gateway accepts within its lifetime.
      if (!this.lastToken) {
        this.scheduleRetry();
        return;
      }
      token = this.lastToken;
    }
    if (this.closedByUser) return; // hung up while the token was being minted
    this.lastToken = token;
    const ws = new WebSocket(wsURL(this.opts.gatewayUrl, token));
    this.ws = ws;
    ws.onopen = () => {
      // Ask to keep the media connection only while it still carries audio;
      // a failed one is useless to keep and the gateway must offer afresh.
      const resumeMedia = this.reconnecting() && this.pc?.connectionState === "connected";
      this.send({
        type: ClientMsgType.Join,
        room: this.opts.room,
        name: this.opts.name,
        flow_id: this.opts.flowId,
        session_token: this.sessionToken || undefined,
        resume_media: resumeMedia || undefined,
      });
      this.startKeepalive();
    };
    ws.onmessage = (ev) => this.onMessage(JSON.parse(ev.data) as RtcMessage);
    ws.onclose = () => {
      this.stopKeepalive();
      this.onSocketClose();
    };
    ws.onerror = () => this.emit({ type: "error", error: new Error("signaling socket error") });
  }

  private async onMessage(m: RtcMessage): Promise<void> {
    switch (m.type) {
      case ServerMsgType.Joined: {
        if (this.reconnecting() && this.participantId && m.participant_id && m.participant_id !== this.participantId) {
          // The gateway admitted us as someone new: the call ended while the
          // socket was down (an older gateway, or a join without resume_media,
          // opens a fresh room instead of refusing). Leave it, end the call.
          this.send({ type: ClientMsgType.Bye });
          this.end("call ended");
          break;
        }
        this.sessionToken = m.session_token ?? "";
        this.edgeIce = m.ice_servers ?? [];
        if (!this.participantId) this.participantId = m.participant_id ?? "";
        if (!this.reconnecting()) {
          this.ensurePC();
          break;
        }
        // The peers known before the drop stay as they are, even ones the
        // gateway does not re-announce: in phone, transfer and handoff rooms
        // it never says peer-left at all, so a missing peer proves nothing.
        // Only a live peer-left, ended or error ends the call.
        this.stopReconnect();
        if (m.media_kept && this.pc) {
          // The gateway kept our media connection: audio never stopped, so
          // nothing to rebuild. Any renegotiation arrives as a normal offer.
          this.emit({ type: "connected" });
          break;
        }
        // The gateway's side of the media is gone: drop ours and let its
        // fresh offer build a new connection.
        this.discardMedia();
        this.ensurePC();
        break;
      }
      case ServerMsgType.Offer: {
        const pc = this.ensurePC();
        try {
          await pc.setRemoteDescription({ type: "offer", sdp: m.sdp });
        } catch (e) {
          // After a rejoin the gateway may re-send an offer this connection
          // already applied, or one that races our pending answer; the
          // signalling state then rejects it. The media is still flowing, so
          // keep the call rather than end it over a duplicate offer, but say so.
          this.emit({ type: "error", error: e instanceof Error ? e : new Error(String(e)) });
          break;
        }
        await this.video.answerOffer(m.sdp!);
        this.remoteDescSet = true;
        for (const c of this.pendingIce.splice(0)) await pc.addIceCandidate(c);
        const answer = await pc.createAnswer();
        await pc.setLocalDescription(answer);
        this.send({ type: ClientMsgType.Answer, sdp: answer.sdp });
        break;
      }
      case ServerMsgType.ICE:
        if (!m.candidate) break;
        if (this.remoteDescSet && this.pc) await this.pc.addIceCandidate(m.candidate);
        else this.pendingIce.push(m.candidate);
        break;
      case ServerMsgType.PeerJoined:
        this.peers.add(m.participant_id ?? "");
        this.emit({ type: "peer-joined", participantId: m.participant_id ?? "", name: m.name });
        break;
      case ServerMsgType.PeerLeft:
        this.peerLeft(m.participant_id ?? "");
        break;
      case ServerMsgType.Ended:
        // Server says the call is over (IVR ended / nobody answered) — terminal,
        // so tear down without reconnecting.
        this.end(m.reason ?? "ended");
        break;
      case ServerMsgType.Error:
        // Refused before `joined` on a rejoin (the call ended while the socket
        // was down, or we may no longer join it): retrying cannot help.
        if (this.reconnecting()) {
          this.end(m.reason ?? "edge error");
          break;
        }
        this.emit({ type: "error", error: new Error(m.reason ?? "edge error") });
        break;
      case ServerMsgType.TransferOK:
        // The target is ringing. This leg stays on the call, muted and deafened
        // server-side, until they answer (`ended`) or don't (`transfer-failed`).
        // Mute the mic here too, as hold does: the server stops the customer
        // hearing this agent, but the call recording taps the mic directly.
        this.micBeforeTransfer = this.micEnabled();
        this.setMuted(true);
        this.emit({ type: "transferring" });
        break;
      case ServerMsgType.TransferFailed:
        if (this.micBeforeTransfer !== null) {
          // The call came back: restore the mic as it was before the transfer.
          this.setMuted(!this.micBeforeTransfer);
          this.micBeforeTransfer = null;
        }
        // The transfer was refused up front (target unavailable / double-transfer
        // / self) or nobody answered ("no answer"): either way this leg still has
        // the call, so this is informational, not an "ended"/"error" teardown
        // signal — the call continues.
        this.emit({ type: "transfer-failed", reason: m.reason ?? "transfer failed" });
        break;
      case ServerMsgType.Answered:
        // The other party accepted (web agent or click-to-call customer).
        this.emit({ type: "answered" });
        break;
      case ServerMsgType.Supervisor:
        this.emit({
          type: "supervisor",
          present: m.present ?? false,
          mode: m.mode ?? "",
          name: m.name ?? "",
        });
        break;
    }
  }

  private ensurePC(): RTCPeerConnection {
    if (this.pc) return this.pc;
    const pc = new RTCPeerConnection({
      iceServers: [...(this.opts.iceServers ?? []), ...toRTCIce(this.edgeIce)],
    });
    for (const t of this.mic!.getTracks()) pc.addTrack(t, this.mic!);
    pc.onicecandidate = (e) => {
      if (e.candidate) this.send({ type: ClientMsgType.ICE, candidate: e.candidate.toJSON() });
    };
    pc.ontrack = (e) => {
      const stream = e.streams[0] ?? new MediaStream([e.track]);
      // Auto-play incoming AUDIO (the IVR voice, the other party) — a calling SDK
      // must sound the call without the integrator wiring an element. Camera
      // and screen video are exposed through remote-video for the UI to render.
      if (e.track.kind === "audio") {
        const el = document.createElement("audio");
        el.autoplay = true;
        (el as HTMLAudioElement & { playsInline?: boolean }).playsInline = true;
        el.srcObject = stream;
        document.body.appendChild(el);
        void el.play().catch(() => {
          /* autoplay may need a gesture; the call UI's tap usually satisfies it */
        });
        this.audioEls.push(el);
        e.track.onended = () => el.remove();
      }
      if (e.track.kind === "video") {
        const track = e.track;
        this.remoteVideoTrack = track;
        const videoStream = new MediaStream([track]);
        const update = () => {
          if (this.remoteVideoTrack !== track) return;
          this.emit({ type: "remote-video", stream: track.muted || track.readyState === "ended" ? null : videoStream });
        };
        track.onmute = update;
        track.onunmute = update;
        track.onended = update;
        update();
      }
      this.emit({ type: "track", kind: e.track.kind as "audio" | "video", stream, track: e.track });
    };
    pc.onconnectionstatechange = () => {
      if (pc.connectionState === "connected") this.emit({ type: "connected" });
    };
    this.pc = pc;
    return pc;
  }

  /** sendDtmf routes a keypress to the room's IVR (data-channel DTMF, not RFC 4733). */
  sendDtmf(digit: string): void {
    this.send({ type: ClientMsgType.DTMF, digit });
  }

  /** micEnabled reports whether the outgoing mic is live (not muted). */
  private micEnabled(): boolean {
    return this.mic?.getAudioTracks().some((t) => t.enabled) ?? false;
  }

  /** mute/unmute the outgoing mic. */
  setMuted(muted: boolean): void {
    this.mic?.getAudioTracks().forEach((t) => (t.enabled = !muted));
  }

  /** hold puts the other party on hold music (the brain injects MOH). The agent
   *  is muted locally so the held party hears only the music. */
  hold(): void {
    this.setMuted(true);
    this.send({ type: ClientMsgType.Hold });
  }

  /** resume takes the other party off hold and unmutes the agent. */
  resume(): void {
    this.send({ type: ClientMsgType.Resume });
    this.setMuted(false);
  }

  /** transfer re-routes the call to another agent or team. To an agent, this
   *  leg waits ("transferring") until they answer — then it ends ("ended") —
   *  or don't, and the call comes back to it ("transfer-failed", reason
   *  "no answer"). To a team, the call goes to the team's queue and this leg
   *  ends ("ended"). */
  transfer(target: { toSip?: string; toTeam?: string }): void {
    this.send({ type: ClientMsgType.Transfer, to_sip: target.toSip, to_team: target.toTeam });
  }

  get sharingScreen(): boolean { return this.video.source === "screen"; }
  get cameraEnabled(): boolean { return this.video.source === "camera"; }
  get localVideoStream(): MediaStream | null { return this.video.stream; }

  startCamera(constraints?: MediaTrackConstraints): Promise<void> { return this.video.startCamera(constraints); }
  stopCamera(): void { this.video.stop("camera"); }
  shareScreen(constraints?: DisplayMediaStreamOptions): Promise<void> { return this.video.shareScreen(constraints); }
  stopScreen(): void { this.video.stop("screen"); }

  /** hangup ends the call (no reconnect). */
  hangup(): void {
    this.closedByUser = true;
    this.send({ type: ClientMsgType.Bye });
    this.teardown();
    this.emit({ type: "ended" });
  }

  private onSocketClose(): void {
    if (this.closedByUser) return;
    // Unexpected drop → rejoin with the session token within the gateway's
    // grace window. Only the signalling socket went away: the media
    // connection, mic, video and audio elements stay as they are, so the call
    // keeps sounding while we retry.
    if (!this.sessionToken || this.opts.reconnectAttempts === 0) {
      this.end("disconnected");
      return;
    }
    this.emit({ type: "reconnecting" });
    if (this.droppedAt === null) {
      this.droppedAt = Date.now();
      this.retryIndex = 0;
      this.giveUpTimer = setTimeout(() => this.end("disconnected"), RECONNECT_WINDOW_MS);
    } else if (Date.now() - this.droppedAt >= RECONNECT_WINDOW_MS) {
      this.end("disconnected");
      return;
    }
    this.scheduleRetry();
  }

  /** reconnecting reports whether a rejoin after a socket drop is under way. */
  private reconnecting(): boolean {
    return this.droppedAt !== null;
  }

  private scheduleRetry(): void {
    const delay = RECONNECT_DELAYS_MS[Math.min(this.retryIndex, RECONNECT_DELAYS_MS.length - 1)];
    this.retryIndex++;
    clearTimeout(this.retryTimer);
    this.retryTimer = setTimeout(() => {
      this.retryTimer = undefined;
      void this.openSocket().catch((e) => {
        this.end(e instanceof Error ? e.message : "reconnect failed");
      });
    }, delay);
  }

  /** stopReconnect clears the reconnect state and cancels its timers. */
  private stopReconnect(): void {
    this.droppedAt = null;
    this.retryIndex = 0;
    clearTimeout(this.retryTimer);
    clearTimeout(this.giveUpTimer);
    this.retryTimer = this.giveUpTimer = undefined;
  }

  private peerLeft(id: string): void {
    this.peers.delete(id);
    this.emit({ type: "peer-left", participantId: id });
    // 1:1 call: when the other party leaves, the call is over. (The IVR is an
    // injected source, not a peer, so it never triggers this — only a real
    // participant leaving does.)
    if (this.peers.size === 0) {
      this.send({ type: ClientMsgType.Bye }); // settle server-side now (don't sit in grace)
      this.end("peer left");
    }
  }

  /** end finishes the call for good: no reconnect follows. */
  private end(reason: string): void {
    this.closedByUser = true;
    this.teardown();
    this.emit({ type: "ended", reason });
  }

  private startKeepalive(): void {
    this.stopKeepalive();
    this.keepaliveTimer = setInterval(() => {
      if (this.ws?.readyState === WebSocket.OPEN) this.send({ type: ClientMsgType.Ping });
    }, CALL_KEEPALIVE_MS);
  }

  private stopKeepalive(): void {
    if (this.keepaliveTimer) {
      clearInterval(this.keepaliveTimer);
      this.keepaliveTimer = undefined;
    }
  }

  /** discardMedia drops the media connection and the video riding on it; the
   *  mic stays, ready for a new connection. */
  private discardMedia(): void {
    this.video.stop(); // release capture; restarting is an explicit gesture
    this.remoteVideoTrack = null;
    this.emit({ type: "remote-video", stream: null });
    this.pc?.close();
    this.pc = null;
    this.remoteDescSet = false;
    this.pendingIce = [];
  }

  private teardown(): void {
    this.stopKeepalive();
    this.stopReconnect();
    this.discardMedia();
    // Borrowed streams are released by their owner; normal calls own the mic.
    if (!this.opts.keepMic) this.mic?.getTracks().forEach((t) => t.stop());
    this.mic = null;
    this.audioEls.forEach((el) => {
      el.srcObject = null;
      el.remove();
    });
    this.audioEls = [];
    if (this.ws && this.ws.readyState <= WebSocket.OPEN) this.ws.close();
    this.ws = null;
  }


  private send(m: RtcMessage): void {
    if (this.ws && this.ws.readyState === WebSocket.OPEN) this.ws.send(JSON.stringify(m));
  }
}

// retire closes a presence socket without its handlers, so its close neither
// reconnects nor reports the agent offline: the caller has already settled
// the agent's state (superseded by another tab, or replaced by a new socket).
function retire(ws: WebSocket): void {
  ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null;
  ws.close();
}

// ── RtcAgent ─────────────────────────────────────────────────────────

export interface RtcAgentOpts {
  gatewayUrl: string;
  /** Agent display name / sip identity. */
  name: string;
  /** A static agent JWT, or getToken to mint a fresh one per (re)connect. */
  token?: string;
  getToken?: () => Promise<string>;
  iceServers?: RTCIceServer[];
}

export type RtcAgentEvent =
  | { type: "online" }
  | { type: "availability"; available: boolean }
  | { type: "reconnecting" }
  | { type: "offline" }
  | { type: "incoming"; room: string; from?: string; auto?: boolean; phone?: boolean }
  | { type: "resume-call"; room: string; auto?: boolean; phone?: boolean }
  | { type: "incoming-canceled"; room: string }
  | { type: "superseded" }
  | { type: "wrap-up"; callId: string; endsAt: string; requireDisposition: boolean }
  | { type: "wrap-up-end"; callId: string }
  | { type: "error"; error: Error };

// The gateway closes an idle presence socket after ~90s with no inbound frame,
// so the client must send a keepalive well within that window. Any frame resets
// the server's read deadline; we re-send `register` (a no-op once registered).
const AGENT_KEEPALIVE_MS = 25_000;

export class RtcAgent extends Emitter<RtcAgentEvent> {
  private ws: WebSocket | null = null;
  private token = "";
  private micPermissionChecked = false;
  private incoming: { room: string; from?: string } | null = null;
  private activeCall: { room: string; call: RtcCall } | null = null; // includes the async answer handshake
  private closedByUser = false;
  private standby = false; // superseded by another tab/device; socket kept open to take over when that one closes
  private keepaliveTimer: ReturnType<typeof setInterval> | undefined;
  private reconnectTimer: ReturnType<typeof setTimeout> | undefined;
  private backoffMs = 1000;

  constructor(private readonly opts: RtcAgentOpts) {
    super();
  }

  /** goOnline registers the agent's presence socket and waits for `incoming`.
   *  It checks mic permission once and immediately stops the temporary stream.
   *  accept() captures a fresh mic for each call, including auto-answer. If the
   *  check is denied, accepting a call retries. The socket auto-reconnects
   *  (re-minting the token) until goOffline(), surviving drops + token expiry. */
  async goOnline(): Promise<void> {
    this.closedByUser = false;
    if (!this.micPermissionChecked && window.isSecureContext && navigator.mediaDevices?.getUserMedia) {
      try {
        const probe = await navigator.mediaDevices.getUserMedia({ audio: true });
        probe.getTracks().forEach((track) => track.stop());
        this.micPermissionChecked = true;
      } catch {
        /* will capture on accept instead */
      }
    }
    if (this.closedByUser) return;
    // Also how a superseded agent takes the rings back (which supersedes the
    // other tab). Retire any current socket so it can't linger registered.
    this.backoffMs = 1000;
    this.standby = false;
    clearTimeout(this.reconnectTimer);
    this.reconnectTimer = undefined;
    if (this.ws) retire(this.ws);
    this.ws = null;
    await this.openSocket();
  }

  /** openSocket mints a fresh token and connects the presence WS. Reused on every
   *  (re)connect, so a dropped socket comes back without the agent reloading. */
  private async openSocket(): Promise<void> {
    this.token = this.opts.getToken ? await this.opts.getToken() : this.opts.token ?? "";
    if (this.closedByUser) return;
    if (!this.token) throw new Error("agent token required (token or getToken)");
    const ws = new WebSocket(wsURL(this.opts.gatewayUrl, this.token));
    this.ws = ws;
    ws.onopen = () => {
      // A reconnecting standby says so: registering plainly would take the
      // rings back from the tab that superseded it. Keepalives below stay plain.
      const reg: RtcMessage = this.standby
        ? { type: ClientMsgType.Register, standby: true }
        : { type: ClientMsgType.Register };
      ws.send(JSON.stringify(reg));
      this.startKeepalive();
    };
    ws.onmessage = (ev) => {
      const m = JSON.parse(ev.data) as RtcMessage;
      if (m.type === ServerMsgType.Ready) {
        // Also how a standby learns it took over: the tab that superseded
        // this one closed, and the gateway handed the rings back.
        this.standby = false;
        this.backoffMs = 1000; // healthy → reset reconnect backoff
        this.emit({ type: "online" });
      } else if (m.type === ServerMsgType.Availability) {
        this.emit({ type: "availability", available: m.available ?? true });
      } else if (m.type === ServerMsgType.Incoming) {
        const room = m.room ?? "";
        const busyRoom = this.incoming?.room ?? this.activeCall?.room;
        if (busyRoom !== undefined) {
          if (room !== busyRoom) this.declineRoom(room);
          return; // duplicate or overlapping ring must not replace the current call
        }
        this.incoming = { room, from: m.from };
        this.emit({ type: "incoming", room: this.incoming.room, from: m.from, auto: m.auto, phone: m.phone });
      } else if (m.type === ServerMsgType.ResumeCall) {
        // The page reloaded mid-call: the gateway names the room still holding
        // this agent's slot. Arm it like a ring so accept() rejoins that room.
        if (this.activeCall !== null || this.incoming !== null) return;
        this.incoming = { room: m.room ?? "" };
        this.emit({ type: "resume-call", room: this.incoming.room, auto: m.auto, phone: m.phone });
      } else if (m.type === ServerMsgType.IncomingCancel) {
        // The server withdrew the ring (advanced to the next agent per the team
        // strategy, or someone else answered). Drop the pending ring so a later
        // accept() no-ops, and tell the UI to dismiss the popup.
        const room = m.room ?? this.incoming?.room ?? "";
        if (!this.incoming || this.incoming.room !== room) return;
        this.incoming = null;
        this.emit({ type: "incoming-canceled", room });
      } else if (m.type === ServerMsgType.Superseded) {
        // Another tab/device registered as this agent and gets the rings now.
        // The socket stays open (keepalives included) as a standby: when that
        // other tab closes, the gateway sends `ready` here and this tab rings
        // again. goOnline() (Tring.takeOver) takes over sooner. A live call is
        // on its own socket and is unaffected.
        this.incoming = null;
        this.standby = true;
        // The socket is healthy, just not the owner: a later drop starts
        // from the short delay, not one grown by earlier failures.
        this.backoffMs = 1000;
        this.emit({ type: "superseded" });
      } else if (m.type === ServerMsgType.WrapUp) {
        // The call ended into wrap-up; re-sent on reconnect with the same ends_at.
        this.emit({
          type: "wrap-up",
          callId: m.call_id ?? "",
          endsAt: m.ends_at ?? "",
          requireDisposition: m.require_disposition ?? false,
        });
      } else if (m.type === ServerMsgType.WrapUpEnd) {
        this.emit({ type: "wrap-up-end", callId: m.call_id ?? "" });
      }
      // Unknown types are ignored, so older servers/clients interoperate.
    };
    ws.onclose = () => {
      this.stopKeepalive();
      if (this.closedByUser) {
        this.emit({ type: "offline" });
        return;
      }
      // Unexpected drop (idle timeout, network blip, gateway redeploy, token
      // expiry): keep the agent online by reconnecting with a fresh token.
      // A standby reconnects too, but as a standby (see onopen): with the flag
      // it no longer takes the rings back, so two tabs cannot flap. It stays
      // superseded until the server answers ready or goOnline() (Tring.takeOver).
      this.emit({ type: "reconnecting" });
      this.scheduleReconnect();
    };
    ws.onerror = () => this.emit({ type: "error", error: new Error("presence socket error") });
  }

  private startKeepalive(): void {
    this.stopKeepalive();
    this.keepaliveTimer = setInterval(() => {
      if (this.ws?.readyState === WebSocket.OPEN) {
        this.ws.send(JSON.stringify({ type: ClientMsgType.Register }));
      }
    }, AGENT_KEEPALIVE_MS);
  }

  private stopKeepalive(): void {
    if (this.keepaliveTimer) {
      clearInterval(this.keepaliveTimer);
      this.keepaliveTimer = undefined;
    }
  }

  private scheduleReconnect(): void {
    if (this.reconnectTimer) return;
    // Jitter (0.7-1.3x) so agents dropped together by a gateway restart do not
    // all come back in the same instant. Doubling and the cap use the base.
    const delay = this.backoffMs * (0.7 + Math.random() * 0.6);
    this.backoffMs = Math.min(this.backoffMs * 2, 10_000); // cap at 10s
    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = undefined;
      if (this.closedByUser) return;
      void this.openSocket().catch(() => this.scheduleReconnect());
    }, delay);
  }

  /** accept answers the current incoming call: it opens a new RtcCall joining the
   *  rung room and returns it (presence stays open for the next call). Call from
   *  the Accept-button gesture so the mic is granted. Returns null if no ring. */
  async accept(): Promise<RtcCall | null> {
    if (!this.incoming) return null;
    const room = this.incoming.room;
    this.incoming = null;
    const call = new RtcCall({
      gatewayUrl: this.opts.gatewayUrl,
      room,
      // The presence socket is long-lived, so this.token was minted whenever it
      // last connected — likely well past the agent JWT's ~5-min TTL. Mint a
      // fresh one for the call socket (and for its reconnects), else the join
      // 401s and the ring rolls on to the next agent.
      token: this.token,
      getToken: this.opts.getToken,
      name: this.opts.name,
      iceServers: this.opts.iceServers,
    });
    const active = { room, call };
    this.activeCall = active;
    try {
      call.on("ended", () => {
        if (this.activeCall === active) this.activeCall = null;
      });
      await call.join();
      if (this.activeCall !== active) return null; // disconnected during capture
      return call;
    } catch (error) {
      if (this.activeCall === active) this.activeCall = null;
      this.declineRoom(room);
      throw error;
    }
  }

  /** decline rejects the current ring: it tells the edge so the router advances to
   *  the next agent immediately (rather than waiting out the ring timeout), then
   *  drops the local ringing state. */
  decline(): void {
    const room = this.incoming?.room;
    this.incoming = null;
    if (room) this.declineRoom(room);
  }

  private declineRoom(room: string): void {
    if (room && this.ws?.readyState === WebSocket.OPEN) {
      this.ws.send(JSON.stringify({ type: ClientMsgType.Decline, room }));
    }
  }

  /** hasIncoming reports whether a call is currently ringing (for auto-answer). */
  hasIncoming(): boolean {
    return this.incoming !== null;
  }

  goOffline(): void {
    this.closedByUser = true;
    this.incoming = null;
    this.activeCall?.call.hangup();
    this.stopKeepalive();
    if (this.reconnectTimer) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = undefined;
    }
    this.ws?.close();
    this.ws = null;
  }
}

// micError turns a getUserMedia DOMException into a friendly message.
function micError(e: unknown): Error {
  const name = (e as DOMException | undefined)?.name;
  switch (name) {
    case "NotAllowedError":
    case "SecurityError":
      return new Error("Microphone blocked — allow microphone access and try again.");
    case "NotFoundError":
    case "OverconstrainedError":
      return new Error("No microphone found on this device.");
    case "NotReadableError":
      return new Error("Your microphone is in use by another app.");
    default:
      return e instanceof Error ? e : new Error("Could not access the microphone.");
  }
}
