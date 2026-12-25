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

// pickStart decides which node of a loaded flow is its Start. The editor
// creates one with the id "node_start", but a flow written through the API
// names its start node anything ("start", "s"): that node is the Start, and the
// editor must not add a second one beside it.
//
// startId is null when the flow has no start node at all (flows from before
// Start existed); the editor then adds one and connects it to the entry node.
//
// drop lists stray start nodes with no connection at all. An older editor
// added one next to an API-written start and saved it as the entry, leaving a
// flow that ends at once; choosing the connected start and dropping the stray
// one repairs it on the next save.
export function pickStart(
  nodes: { id: string; type: string }[],
  edges: { from: string; to: string }[],
  entry: string,
): { startId: string | null; drop: string[] } {
  const starts = nodes.filter((n) => n.type === "start").map((n) => n.id);
  if (starts.length === 0) return { startId: null, drop: [] };
  const leads = (id: string) => edges.some((e) => e.from === id);
  const touched = (id: string) => edges.some((e) => e.from === id || e.to === id);
  const connected = starts.filter(leads);
  let startId = starts[0];
  if (starts.includes(entry) && (leads(entry) || connected.length === 0)) startId = entry;
  else if (connected.length > 0) startId = connected[0];
  return { startId, drop: starts.filter((id) => id !== startId && !touched(id)) };
}
