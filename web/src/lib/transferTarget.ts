// The Transfer node's "Transfer to" choice. One select drives mutually
// exclusive config keys: team, agent_sip or number; none = ring all agents.
// A team or agent can also come from a call variable ({{agent}}), typed into
// its own box.

// VarMode remembers that a "from a variable" choice is selected while its box
// is still empty: an empty agent_sip in the config is otherwise the same as
// "ring all agents".
export type VarMode = "" | "agent" | "team";

export function transferTargetOf(config: Record<string, any>, mode: VarMode): string {
  if (config.number !== undefined) return "number";
  const team = String(config.team || "");
  const agent = String(config.agent_sip || "");
  if (mode === "team" || team.includes("{{")) return "team_var";
  if (mode === "agent" || agent.includes("{{")) return "agent_var";
  if (team) return `team:${team}`;
  if (agent) return `agent:${agent}`;
  return "";
}

export function withTransferTarget(
  config: Record<string, any>,
  target: string,
): { config: Record<string, any>; mode: VarMode } {
  const next = { ...config };
  delete next.team;
  delete next.agent_sip;
  delete next.number;
  delete next.ring_seconds;
  delete next.caller_id;
  let mode: VarMode = "";
  if (target === "number") next.number = "";
  else if (target === "agent_var") {
    next.agent_sip = "";
    mode = "agent";
  } else if (target === "team_var") {
    next.team = "";
    mode = "team";
  } else if (target.startsWith("team:")) next.team = target.slice(5);
  else if (target.startsWith("agent:")) next.agent_sip = target.slice(6);
  // max_wait is the wait for one agent; a team has its own on the Teams page.
  if (!isAgentTarget(target)) delete next.max_wait;
  return { config: next, mode };
}

// isAgentTarget: the choice rings one agent (named, or from a variable).
export function isAgentTarget(target: string): boolean {
  return target === "agent_var" || target.startsWith("agent:");
}
