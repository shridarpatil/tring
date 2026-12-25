import test from "node:test";
import assert from "node:assert/strict";
import { isAgentTarget, transferTargetOf, withTransferTarget } from "./transferTarget.ts";

test("transferTargetOf: fixed targets", () => {
  assert.equal(transferTargetOf({ team: "", agent_sip: "" }, ""), "");
  assert.equal(transferTargetOf({ number: "" }, ""), "number");
  assert.equal(transferTargetOf({ team: "support" }, ""), "team:support");
  assert.equal(transferTargetOf({ agent_sip: "asha" }, ""), "agent:asha");
});

test("transferTargetOf: a {{variable}} target opens as the variable choice", () => {
  assert.equal(transferTargetOf({ agent_sip: "{{agent}}" }, ""), "agent_var");
  assert.equal(transferTargetOf({ team: "{{team}}" }, ""), "team_var");
});

test("transferTargetOf: the variable choice stays selected while its box is empty", () => {
  assert.equal(transferTargetOf({ agent_sip: "" }, "agent"), "agent_var");
  assert.equal(transferTargetOf({ team: "" }, "team"), "team_var");
  // A phone number still wins: it is a different kind of target.
  assert.equal(transferTargetOf({ number: "+91" }, "agent"), "number");
});

test("withTransferTarget: one target at a time, other settings kept", () => {
  const base = { team: "support", agent_sip: "", priority: true, label: "L", ring_seconds: 20, caller_id: "x" };
  assert.deepEqual(withTransferTarget(base, "agent_var"), { config: { priority: true, label: "L", agent_sip: "" }, mode: "agent" });
  assert.deepEqual(withTransferTarget(base, "team_var"), { config: { priority: true, label: "L", team: "" }, mode: "team" });
  assert.deepEqual(withTransferTarget(base, "agent:asha"), { config: { priority: true, label: "L", agent_sip: "asha" }, mode: "" });
  assert.deepEqual(withTransferTarget(base, "team:sales"), { config: { priority: true, label: "L", team: "sales" }, mode: "" });
  assert.deepEqual(withTransferTarget(base, "number"), { config: { priority: true, label: "L", number: "" }, mode: "" });
  assert.deepEqual(withTransferTarget(base, ""), { config: { priority: true, label: "L" }, mode: "" });
});

test("withTransferTarget: the agent wait time stays with an agent target only", () => {
  const base = { agent_sip: "asha", max_wait: 45 };
  assert.deepEqual(withTransferTarget(base, "agent:ravi").config, { agent_sip: "ravi", max_wait: 45 });
  assert.deepEqual(withTransferTarget(base, "agent_var").config, { agent_sip: "", max_wait: 45 });
  assert.deepEqual(withTransferTarget(base, "team:sales").config, { team: "sales" });
  assert.deepEqual(withTransferTarget(base, "number").config, { number: "" });
  assert.deepEqual(withTransferTarget(base, "").config, {});
});

test("isAgentTarget", () => {
  assert.equal(isAgentTarget("agent:asha"), true);
  assert.equal(isAgentTarget("agent_var"), true);
  assert.equal(isAgentTarget("team:sales"), false);
  assert.equal(isAgentTarget("team_var"), false);
  assert.equal(isAgentTarget(""), false);
});
