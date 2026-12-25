import test from "node:test";
import assert from "node:assert/strict";
import { fullStepText } from "./callDetail.ts";

test("fullStepText: a condition step reads as the rule, not its internal id", () => {
  assert.equal(
    fullStepText({ node_id: "c", node_type: "condition", action: "branch", detail: "lang equals en", outcome: "rule:x7k2p9" }),
    "Condition — lang equals en",
  );
  assert.equal(
    fullStepText({ node_id: "c", node_type: "condition", action: "branch", detail: "lang: otherwise", outcome: "default" }),
    "Condition — lang: otherwise",
  );
  assert.equal(fullStepText({ node_id: "c", node_type: "condition", action: "branch", outcome: "default" }), "Condition");
});
