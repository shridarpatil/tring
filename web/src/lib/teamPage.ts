// Pure helpers for the manager's team page (/my-teams/<name>): the page loads
// every member and today's calls in one poll, so search and paging happen in
// the browser. Kept free of Vue so they are unit-testable.
import type { Call } from "../api/types";
import { callOutcome } from "./status.ts";

/** Rows per page on the members and calls tabs. */
export const TEAM_PAGE_SIZE = 25;

/** list-team-calls-today's backstop LIMIT; at this size older calls are cut off. */
export const TEAM_CALLS_CAP = 500;

interface Named {
  display_name?: string;
  sip_username: string;
}

/** Members (or add-member candidates) whose name or username contains q. */
export function filterMembers<T extends Named>(list: T[], q: string): T[] {
  const needle = q.trim().toLowerCase();
  if (!needle) return list;
  return list.filter(
    (m) => (m.display_name ?? "").toLowerCase().includes(needle) || m.sip_username.toLowerCase().includes(needle),
  );
}

const digitsOnly = (s: string) => s.replace(/\D/g, "");

export interface CallFilter {
  q: string;
  /** A callOutcome value (ended, abandoned, missed, failed, …); "" for any. */
  status: string;
  /** A disposition id; "" for any. */
  disposition: string;
}

/**
 * Today's calls narrowed by status, disposition and a search box that takes a
 * phone number in any format, a client ref, an agent name or the start of a
 * call id. Numbers are compared as shown, so masked digits can't be searched.
 */
export function filterCalls(list: Call[], f: CallFilter): Call[] {
  const needle = f.q.trim().toLowerCase();
  // "+91 90000-412" should find +919000041270: compare digits when the query
  // is written like a number.
  const digits = /^[\d\s+()-]+$/.test(needle) ? digitsOnly(needle) : "";
  return list.filter((c) => {
    if (f.status && callOutcome(c) !== f.status) return false;
    if (f.disposition && c.disposition?.id !== f.disposition) return false;
    if (!needle) return true;
    if (digits.length >= 3 && (digitsOnly(c.from_number).includes(digits) || digitsOnly(c.to_number).includes(digits))) {
      return true;
    }
    return (
      c.id.toLowerCase().startsWith(needle) ||
      c.from_number.toLowerCase().includes(needle) ||
      c.to_number.toLowerCase().includes(needle) ||
      (c.client_ref ?? "").toLowerCase().includes(needle) ||
      (c.agent_name ?? "").toLowerCase().includes(needle)
    );
  });
}

/** The distinct dispositions recorded on these calls, by name. */
export function callDispositions(list: Call[]): { id: string; name: string }[] {
  const seen = new Map<string, string>();
  for (const c of list) if (c.disposition) seen.set(c.disposition.id, c.disposition.name);
  return [...seen].map(([id, name]) => ({ id, name })).sort((a, b) => a.name.localeCompare(b.name));
}

/** The distinct outcomes (see callOutcome) on these calls, sorted. */
export function callStatuses(list: Call[]): string[] {
  return [...new Set(list.map(callOutcome))].sort();
}

/**
 * One page of list. The page is clamped into range, because a poll or a
 * removed member can shrink the list under the page being viewed.
 */
export function pageSlice<T>(list: T[], page: number, size: number): { items: T[]; page: number } {
  const last = Math.max(1, Math.ceil(list.length / size));
  const p = Math.min(Math.max(1, Math.floor(page) || 1), last);
  return { items: list.slice((p - 1) * size, p * size), page: p };
}

/** Seconds a live call has been talking (or ringing, before the answer). */
export function liveSeconds(c: Pick<Call, "started_at" | "answered_at">, now: number): number {
  const since = Date.parse(c.answered_at || c.started_at);
  if (Number.isNaN(since)) return 0;
  return Math.max(0, Math.floor((now - since) / 1000));
}

/** Running clock: "0:09", "5:12", "1:02:07". */
export function fmtClock(secs: number): string {
  const s = Math.max(0, Math.floor(secs));
  const mm = Math.floor(s / 60) % 60;
  const ss = String(s % 60).padStart(2, "0");
  const h = Math.floor(s / 3600);
  return h > 0 ? `${h}:${String(mm).padStart(2, "0")}:${ss}` : `${mm}:${ss}`;
}
