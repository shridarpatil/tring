import test from "node:test";
import assert from "node:assert/strict";
import { CONDITION_OPS, conditionRules, newRuleId, opLabel, ruleText, staleRuleHandles } from "./condition.ts";

test("CONDITION_OPS: the operators in plain English, in menu order", () => {
  assert.deepEqual(
    CONDITION_OPS.map((o) => o.op),
    ["eq", "ne", "gt", "lt", "gte", "lte"],
  );
  assert.deepEqual(
    CONDITION_OPS.map((o) => o.label),
    ["equals", "not equals", "greater than", "less than", "greater than or equal to", "less than or equal to"],
  );
});

test("opLabel: an operator the editor doesn't know shows as written", () => {
  assert.equal(opLabel("gte"), "greater than or equal to");
  assert.equal(opLabel("contains"), "contains");
});

test("ruleText: operator words then the value", () => {
  assert.equal(ruleText({ id: "a", op: "gte", value: "10" }), "greater than or equal to 10");
  assert.equal(ruleText({ id: "a", op: "eq", value: "en" }), "equals en");
});

test("newRuleId: six lowercase characters, never one already in use", () => {
  for (let i = 0; i < 50; i++) {
    const id = newRuleId(["abc123"]);
    assert.match(id, /^[a-z0-9]{6}$/);
    assert.notEqual(id, "abc123");
  }
});

test("conditionRules: tolerates a config written by hand", () => {
  assert.deepEqual(conditionRules(undefined), []);
  assert.deepEqual(conditionRules({}), []);
  assert.deepEqual(conditionRules({ rules: "x" }), []);
  assert.deepEqual(
    conditionRules({ rules: [null, "x", { op: "eq", value: "en" }, { id: "", op: "eq" }, { id: "a", op: "ne", value: "hi" }, { id: "b" }] }),
    [
      { id: "a", op: "ne", value: "hi" },
      { id: "b", op: "eq", value: "" },
    ],
  );
});

test("staleRuleHandles: exits of removed rules, never Otherwise", () => {
  const config = { rules: [{ id: "a", op: "eq", value: "en" }] };
  assert.deepEqual(staleRuleHandles(config, ["rule:a", "rule:gone", "default", "rule:old"]), ["rule:gone", "rule:old"]);
  assert.deepEqual(staleRuleHandles(config, ["rule:a", "default"]), []);
  assert.deepEqual(staleRuleHandles(undefined, ["rule:a", "default"]), ["rule:a"]);
});

test("conditionRules: a value written as a JSON number shows as that number", () => {
  assert.deepEqual(conditionRules({ rules: [{ id: "a", op: "gt", value: 18 }] }), [{ id: "a", op: "gt", value: "18" }]);
});
