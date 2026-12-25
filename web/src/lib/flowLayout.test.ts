import test from "node:test";
import assert from "node:assert/strict";
import { nodePosition, pickStart } from "./flowLayout.ts";

test("nodePosition: a saved position is kept", () => {
  assert.deepEqual(nodePosition({ x: 12, y: -40 }, 3), { x: 12, y: -40 });
  assert.deepEqual(nodePosition({ x: 0, y: 0 }, 3), { x: 0, y: 0 });
});

test("nodePosition: a node saved without one (through the API) is laid out in a column", () => {
  assert.deepEqual(nodePosition(undefined, 0), { x: 320, y: 80 });
  assert.deepEqual(nodePosition(null, 2), { x: 320, y: 400 });
  assert.deepEqual(nodePosition({}, 1), { x: 320, y: 240 });
  assert.deepEqual(nodePosition({ x: "a", y: 1 }, 1), { x: 320, y: 240 });
  assert.deepEqual(nodePosition({ x: NaN, y: 1 }, 0), { x: 320, y: 80 });
});

const n = (id: string, type = "greeting") => ({ id, type });
const e = (from: string, to: string) => ({ from, to });

test("pickStart: the editor's own start node", () => {
  assert.deepEqual(pickStart([n("node_start", "start"), n("g")], [e("node_start", "g")], "node_start"), { startId: "node_start", drop: [] });
});

test("pickStart: a flow written through the API keeps its own start node, whatever its id", () => {
  assert.deepEqual(pickStart([n("start", "start"), n("t")], [e("start", "t")], "start"), { startId: "start", drop: [] });
  assert.deepEqual(pickStart([n("s", "start"), n("t")], [], "s"), { startId: "s", drop: [] });
});

test("pickStart: no start node at all (flows from before Start existed)", () => {
  assert.deepEqual(pickStart([n("g"), n("m")], [e("g", "m")], "g"), { startId: null, drop: [] });
  assert.deepEqual(pickStart([], [], ""), { startId: null, drop: [] });
});

test("pickStart: a second, unconnected Start the editor once added is dropped", () => {
  // Saved by an older editor: entry points at the stray one, which leads nowhere.
  assert.deepEqual(
    pickStart([n("start", "start"), n("t"), n("node_start", "start")], [e("start", "t")], "node_start"),
    { startId: "start", drop: ["node_start"] },
  );
});

test("pickStart: two connected starts are both kept; the entry one is the start", () => {
  assert.deepEqual(
    pickStart([n("a", "start"), n("b", "start"), n("t")], [e("a", "t"), e("b", "t")], "b"),
    { startId: "b", drop: [] },
  );
});
