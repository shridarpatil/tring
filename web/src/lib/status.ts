// Shared status → UI mappings so Dashboard, Calls, Agents, and Trunks render
// the same state identically. One source of truth for the live-state language.

type SignalState = "online" | "on_call" | "away" | "wrap_up" | "offline" | "ringing";
type BadgeTone = "neutral" | "success" | "live" | "danger" | "warning" | "accent";

// Agent presence (agents.status from FreeSWITCH).
export function agentSignalState(status?: string): SignalState {
  switch (status) {
    case "online":
      return "online";
    case "on_call":
      return "on_call";
    case "away":
      return "away";
    case "wrap_up":
      return "wrap_up";
    default:
      return "offline";
  }
}

/** The call fields callOutcome reads; every calls list carries them. */
export interface OutcomeCall {
  status: string;
  hangup_cause?: string;
  agent_id?: string;
  ended_at?: string;
  missed?: boolean;
  ivr_path?: { node_type: string; outcome: string }[];
}

/**
 * What became of a call, for the status badge and filters. The stored status
 * is only ringing | answered | ended | failed, so an ended call is split here
 * by the same rules the dashboard's "today" counters use:
 *   missed    = nobody took it: it never reached a gateway (hangup_cause
 *               "missed"), or (My calls) it rang the viewer unanswered.
 *   abandoned = it was sent to a team or agent (a "transfer" IVR step) and
 *               ended with no agent connected and no transfer completed.
 * Everything else keeps its stored status.
 */
export function callOutcome(c: OutcomeCall): string {
  if (c.missed || c.hangup_cause === "missed") return "missed";
  if (c.status !== "ended" || c.agent_id) return c.status;
  const transfers = (c.ivr_path ?? []).filter((s) => s.node_type === "transfer");
  if (transfers.length > 0 && !transfers.some((s) => s.outcome === "completed")) return "abandoned";
  return c.status;
}

// Call lifecycle status → badge tone.
export function callStatusTone(status: string): BadgeTone {
  switch (status) {
    case "answered":
    case "in_progress":
    case "live":
      return "live";
    case "ringing":
      return "accent";
    case "completed":
    case "ended":
      return "success";
    case "abandoned":
      return "warning";
    case "missed":
    case "failed":
    case "busy":
    case "no_answer":
    case "canceled":
    case "cancelled":
      return "danger";
    default:
      return "neutral";
  }
}

// SIP trunk registration state → badge tone.
export function trunkStatusTone(status?: string): BadgeTone {
  switch (status) {
    case "online":
      return "success";
    case "connecting":
      return "warning";
    case "not_loaded":
    case "offline":
      return "danger";
    default:
      return "neutral";
  }
}
