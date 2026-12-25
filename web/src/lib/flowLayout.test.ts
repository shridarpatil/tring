import test from "node:test";
import assert from "node:assert/strict";
import { nodePosition } from "./flowLayout.ts";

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
