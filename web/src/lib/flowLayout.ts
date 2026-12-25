// nodePosition returns where a flow node sits on the editor canvas. A flow
// written through the API may leave `position` out (the call engine ignores
// it), and Vue Flow cannot draw or save a node without one, so such a node
// gets a slot in a simple column by its index instead of breaking the editor.
export function nodePosition(p: unknown, index: number): { x: number; y: number } {
  const pos = p as { x?: unknown; y?: unknown } | null | undefined;
  if (pos && typeof pos.x === "number" && typeof pos.y === "number" && Number.isFinite(pos.x) && Number.isFinite(pos.y)) {
    return { x: pos.x, y: pos.y };
  }
  return { x: 320, y: 80 + index * 160 };
}
