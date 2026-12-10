import test from "node:test";
import assert from "node:assert/strict";
import { agentSignalState, callOutcome, callStatusTone } from "./status.ts";

test("agentSignalState maps wrap_up to its own state", () => {
  assert.equal(agentSignalState("wrap_up"), "wrap_up");
  assert.equal(agentSignalState("bogus"), "offline");
});

test("callOutcome splits ended calls into missed and abandoned", () => {
  const transfer = (outcome: string) => ({ node_type: "transfer", outcome });
  // Stored statuses pass through.
  assert.equal(callOutcome({ status: "ringing" }), "ringing");
  assert.equal(callOutcome({ status: "answered", agent_id: "a" }), "answered");
  assert.equal(callOutcome({ status: "failed" }), "failed");
  assert.equal(callOutcome({ status: "ended", agent_id: "a", ivr_path: [transfer("no_answer")] }), "ended");
  // IVR-only call that never asked for an agent is a normal end.
  assert.equal(callOutcome({ status: "ended", ivr_path: [{ node_type: "play", outcome: "ok" }] }), "ended");
  assert.equal(callOutcome({ status: "ended" }), "ended");
  // Sent to a team, nobody connected.
  assert.equal(callOutcome({ status: "ended", ivr_path: [transfer("no_answer")] }), "abandoned");
  // A later transfer to a phone number that connected is not abandoned.
  assert.equal(callOutcome({ status: "ended", ivr_path: [transfer("no_answer"), transfer("completed")] }), "ended");
  // Never reached a gateway, or rang the viewer unanswered.
  assert.equal(callOutcome({ status: "ended", hangup_cause: "missed" }), "missed");
  assert.equal(callOutcome({ status: "ended", agent_id: "a", missed: true }), "missed");
  assert.equal(callStatusTone("abandoned"), "warning");
  assert.equal(callStatusTone("missed"), "danger");
});
