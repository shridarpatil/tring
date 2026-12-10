import test from "node:test";
import assert from "node:assert/strict";
import { filterMembers, filterCalls, callDispositions, callStatuses, pageSlice, liveSeconds, fmtClock } from "./teamPage.ts";
import type { Call } from "../api/types.ts";

const call = (o: Partial<Call>): Call => ({
  id: "9a3f0000-0000-4000-8000-000000000001",
  direction: "inbound",
  status: "completed",
  from_number: "+919000041270",
  to_number: "+918055500110",
  leg_id: "",
  started_at: "2026-12-10T09:00:00Z",
  ...o,
});

test("filterMembers matches name or username, any case; empty query keeps all", () => {
  const list = [
    { display_name: "Asha Rao", sip_username: "asha@example.com" },
    { sip_username: "kiran.iyer@example.com" },
  ];
  assert.equal(filterMembers(list, "  ").length, 2);
  assert.deepEqual(filterMembers(list, "ASHA"), [list[0]]);
  assert.deepEqual(filterMembers(list, "iyer"), [list[1]]);
  assert.equal(filterMembers(list, "nobody").length, 0);
});

test("filterCalls finds a number however it is typed", () => {
  const list = [call({}), call({ id: "b", from_number: "+919000088213" })];
  const f = { status: "", disposition: "" };
  assert.equal(filterCalls(list, { ...f, q: "+91 90000-412" }).length, 1);
  assert.equal(filterCalls(list, { ...f, q: "5550 0110" }).length, 2); // to_number
  assert.equal(filterCalls(list, { ...f, q: "" }).length, 2);
  // Two digits is too loose to treat as a number; it still matches as text.
  assert.equal(filterCalls(list, { ...f, q: "41" }).length, 1);
});

test("filterCalls matches agent, client ref and call id prefix", () => {
  const list = [
    call({ agent_name: "Meera Shetty" }),
    call({ id: "77aa1111-x", client_ref: "Visitor-7f3a", agent_name: "Asha Rao" }),
  ];
  const f = { status: "", disposition: "" };
  assert.equal(filterCalls(list, { ...f, q: "meera" })[0], list[0]);
  assert.equal(filterCalls(list, { ...f, q: "visitor-7F" })[0], list[1]);
  assert.equal(filterCalls(list, { ...f, q: "77AA" })[0], list[1]);
  assert.equal(filterCalls(list, { ...f, q: "a1111" }).length, 0); // id is prefix-only
});

test("filterCalls combines status and disposition with the search", () => {
  const list = [
    call({ status: "completed", disposition: { id: "d1", name: "Resolved" } }),
    call({ status: "failed" }),
    call({ status: "completed", disposition: null }),
  ];
  assert.equal(filterCalls(list, { q: "", status: "completed", disposition: "" }).length, 2);
  assert.equal(filterCalls(list, { q: "", status: "", disposition: "d1" }).length, 1);
  assert.equal(filterCalls(list, { q: "90000", status: "failed", disposition: "d1" }).length, 0);
});

test("callDispositions and callStatuses list distinct values, sorted", () => {
  const list = [
    call({ status: "failed", disposition: { id: "d2", name: "Resolved" } }),
    call({ disposition: { id: "d1", name: "Callback" } }),
    call({ disposition: { id: "d2", name: "Resolved" } }),
    call({}),
  ];
  assert.deepEqual(callDispositions(list), [
    { id: "d1", name: "Callback" },
    { id: "d2", name: "Resolved" },
  ]);
  assert.deepEqual(callStatuses(list), ["completed", "failed"]);
});

test("the status filter works on the outcome, so abandoned and missed can be picked", () => {
  const list = [
    call({ status: "ended", agent_id: "a" }),
    call({ status: "ended", ivr_path: [{ node_id: "n", node_type: "transfer", action: "", outcome: "no_answer" }] }),
    call({ status: "ended", hangup_cause: "missed" }),
    call({ status: "failed" }),
  ];
  assert.deepEqual(callStatuses(list), ["abandoned", "ended", "failed", "missed"]);
  const f = { q: "", disposition: "" };
  assert.deepEqual(filterCalls(list, { ...f, status: "abandoned" }), [list[1]]);
  assert.deepEqual(filterCalls(list, { ...f, status: "missed" }), [list[2]]);
  assert.deepEqual(filterCalls(list, { ...f, status: "ended" }), [list[0]]);
});

test("pageSlice clamps a page left past the end of a shrunken list", () => {
  const list = Array.from({ length: 30 }, (_, i) => i);
  assert.deepEqual(pageSlice(list, 2, 25), { items: [25, 26, 27, 28, 29], page: 2 });
  assert.equal(pageSlice(list.slice(0, 10), 2, 25).page, 1);
  assert.equal(pageSlice(list.slice(0, 10), 2, 25).items.length, 10);
  assert.deepEqual(pageSlice([], 3, 25), { items: [], page: 1 });
  assert.equal(pageSlice(list, 0, 25).page, 1);
});

test("liveSeconds counts from the answer, else from the start, never negative", () => {
  const now = Date.parse("2026-12-10T09:05:12Z");
  assert.equal(liveSeconds({ started_at: "2026-12-10T09:00:00Z" }, now), 312);
  assert.equal(liveSeconds({ started_at: "2026-12-10T09:00:00Z", answered_at: "2026-12-10T09:05:03Z" }, now), 9);
  assert.equal(liveSeconds({ started_at: "2026-12-10T09:06:00Z" }, now), 0); // clock skew
  assert.equal(liveSeconds({ started_at: "" }, now), 0);
});

test("fmtClock", () => {
  assert.equal(fmtClock(9), "0:09");
  assert.equal(fmtClock(312), "5:12");
  assert.equal(fmtClock(3727), "1:02:07");
});
