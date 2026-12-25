// The Condition node's rules, shared by its canvas card and its properties
// form. The operator codes and their meaning mirror internal/ivr/condition.go.

export type ConditionOp = "eq" | "ne" | "gt" | "lt" | "gte" | "lte";

export interface ConditionRule {
  id: string; // names the rule's exit ("rule:<id>"), so editing its value keeps the edge
  op: ConditionOp;
  value: string;
}

// In the order the operator menu lists them. The labels are plain English on
// purpose: flow authors are not expected to read "gte".
export const CONDITION_OPS: { op: ConditionOp; label: string }[] = [
  { op: "eq", label: "equals" },
  { op: "ne", label: "not equals" },
  { op: "gt", label: "greater than" },
  { op: "lt", label: "less than" },
  { op: "gte", label: "greater than or equal to" },
  { op: "lte", label: "less than or equal to" },
];

export function opLabel(op: string): string {
  return CONDITION_OPS.find((o) => o.op === op)?.label ?? op;
}

export function ruleText(rule: ConditionRule): string {
  return `${opLabel(rule.op)} ${rule.value}`;
}

export function newRuleId(existing: string[]): string {
  const chars = "abcdefghijklmnopqrstuvwxyz0123456789";
  for (;;) {
    let id = "";
    for (let i = 0; i < 6; i++) id += chars[Math.floor(Math.random() * chars.length)];
    if (!existing.includes(id)) return id;
  }
}

// conditionRules reads a node config's rules. A flow saved through the API can
// hold anything, so entries the server would skip (no id) are dropped here too.
export function conditionRules(config: Record<string, any> | undefined): ConditionRule[] {
  const raw = config?.rules;
  if (!Array.isArray(raw)) return [];
  const out: ConditionRule[] = [];
  for (const r of raw) {
    if (!r || typeof r !== "object" || typeof r.id !== "string" || r.id === "") continue;
    out.push({
      id: r.id,
      op: typeof r.op === "string" ? (r.op as ConditionOp) : "eq",
      // A value saved through the API as a number (18) still shows as "18".
      value: typeof r.value === "string" ? r.value : typeof r.value === "number" ? String(r.value) : "",
    });
  }
  return out;
}

// staleRuleHandles picks, from the exits a condition node has edges on, those
// whose rule no longer exists. The editor drops their edges when a rule is
// removed, so no line is left hanging from an exit that is gone.
export function staleRuleHandles(config: Record<string, any> | undefined, handles: string[]): string[] {
  const live = new Set(conditionRules(config).map((r) => `rule:${r.id}`));
  return handles.filter((h) => h.startsWith("rule:") && !live.has(h));
}
