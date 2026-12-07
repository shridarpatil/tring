<script setup lang="ts">
import { ref, computed, onUnmounted } from "vue";
import { usePoll } from "../../composables/usePoll";
import type { RouteLocationRaw } from "vue-router";
import type { Agent, Call, QueueDepth, Queues, StatsOverview } from "../../api/types";
import { Panel, LevelMeter, KpiCard } from "../ui";
import MiniBarChart from "../MiniBarChart.vue";
import DashAlerts from "./DashAlerts.vue";
import TeamBoard from "./TeamBoard.vue";
import AgentBoard from "./AgentBoard.vue";
import {
  sharedSla,
  breachingCount,
  buildAlerts,
  callSlaBadge,
  filterLiveCalls,
  fmtMMSS,
  type CallFilter,
  liveCallBadge,
  liveCallSecs,
  longestWait,
  sortLiveCalls,
} from "../../lib/liveDashboard";
import { api } from "../../api/client";
import { SupervisorSession, type SuperviseMode } from "../../lib/supervisor";
import { errMessage } from "../../lib/errors";
import { toast } from "../../lib/toast";

// The live ops dashboard body, fed by the caller: the admin dashboard and a
// supervisor's /agent page pass the SSE stream, an agent's or team manager's
// /agent page their role-scoped snapshot (/v1/me/dashboard).
const props = withDefaults(
  defineProps<{
    calls: Call[];
    agents: Agent[];
    queues: Queues;
    stats: StatsOverview | null;
    ready: boolean;
    showAlerts?: boolean;
    // Whether a live call offers Listen/Whisper/Barge (the server re-checks).
    canSupervise?: (c: Call) => boolean;
    // Passed through to TeamBoard; unset keeps the admin Settings link.
    teamLink?: (team: QueueDepth) => RouteLocationRaw | null;
    // Trend-strip label for stats.abandoned_today ("Missed" on a personal view).
    abandonedLabel?: string;
  }>(),
  { showAlerts: true, canSupervise: () => true, teamLink: undefined, abandonedLabel: "Abandoned" },
);

// Ticking clock: drives live call/agent durations between server updates. Durations
// are derived from started_at/answered_at + this clock, so they tick every second
// AND stay exactly correct — no drift, no waiting on the server to see them move.
const now = ref(Date.now());

// ── KPI derivations ───────────────────────────────────────────────────
const teams = computed(() => props.queues.queues);
const alerts = computed(() => buildAlerts(teams.value, now.value));
const hasTalking = computed(() => props.calls.some((c) => c.status === "answered"));
const waitingNow = computed(() => teams.value.reduce((n, t) => n + t.waiting_since.length, 0));
const longestNow = computed(() => Math.max(0, ...teams.value.map((t) => longestWait(t, now.value))));
const breachingNow = computed(() => teams.value.reduce((n, t) => n + breachingCount(t, now.value), 0));
const slaLimit = computed(() => sharedSla(teams.value));

// ── live calls: waiting callers first, filterable ─────────────────────
const callFilters: { key: CallFilter; label: string }[] = [
  { key: "all", label: "All" },
  { key: "waiting", label: "Waiting" },
  { key: "talking", label: "Talking" },
];
const callFilter = ref<CallFilter>("all");
// The supervised call stays listed under any filter so its controls stay reachable.
const shownCalls = computed(() => filterLiveCalls(sortLiveCalls(props.calls), callFilter.value, active.value?.callId));

// ── live-call row presentation ────────────────────────────────────────
function callerLabel(c: Call): string {
  // The embedder's client_ref is the caller's identity when there is one.
  if (c.client_ref) return c.client_ref;
  if (c.source === "web") return "Web visitor";
  return c.from_number || "Unknown";
}
// Who the call is ringing right now (agent names; live events only). The team
// name alone is skipped: the Team column already shows it.
function ringingLabel(c: Call): string {
  if (c.phase !== "ringing" || !c.ring_target || c.ring_target === c.queue_team) return "";
  return c.ring_target;
}

// ── supervisor (Listen/Whisper/Barge) ─────────────────────────────────
// v1 simplification: only ONE supervise session at a time across the whole
// dashboard (a single `active` ref, not one per row).
const active = ref<{ callId: string; mode: SuperviseMode; session: SupervisorSession } | null>(null);

const SUPERVISE_LABELS: Record<SuperviseMode, string> = { monitor: "Monitor", whisper: "Whisper", barge: "Barge" };

async function startSupervise(c: Call): Promise<void> {
  // Switching targets mid-session must hang up the previous one — otherwise
  // its WebSocket/PeerConnection stay open and, in whisper/barge, the
  // operator keeps transmitting into the old call's room.
  if (active.value) {
    active.value.session.hangup();
    active.value = null;
  }
  try {
    const creds = await api.supervise(c.id);
    const session = new SupervisorSession(creds.gateway_url, creds.room, creds.token, creds.ice_servers || []);
    session.onClose = (reason) => {
      // Only clear if this is still the active session (guard against races).
      if (active.value?.session === session) active.value = null;
      if (reason) toast.error(reason);
    };
    await session.connect("monitor");
    active.value = { callId: c.id, mode: "monitor", session };
  } catch (e) {
    toast.error(errMessage(e, "Could not start supervising this call"));
  }
}
function setMode(mode: SuperviseMode): void {
  if (!active.value) return;
  active.value.session.setMode(mode);
  active.value.mode = mode;
}
function stopSupervise(): void {
  active.value?.session.hangup();
  active.value = null;
}

// Leaving the page must not leave a supervise session (socket, peer
// connection, mic) running in the background.
onUnmounted(stopSupervise);

// Clock tick for live call/agent durations — pure local UI, no network.
usePoll(() => (now.value = Date.now()), 1000);
</script>

<template>
  <div v-if="!ready" class="text-lighter">Loading…</div>

  <template v-else>
    <DashAlerts v-if="showAlerts" :alerts="alerts" :now-ms="now" />

    <!-- Trend strip: today so far -->
    <!-- hstack only adds wrapping: the chart drops to its own line on narrow screens -->
    <div class="card p-4 trend-strip hstack">
      <div class="vstack gap-2" style="flex: 0 0 15rem">
        <div class="hstack">
          <div style="flex: 1">
            <div class="trend-num">{{ stats?.calls_today ?? 0 }}</div>
            <small class="text-light">Calls today</small>
          </div>
          <div style="flex: 1">
            <div class="trend-num" style="color: var(--success)">{{ stats?.answered_pct ?? 0 }}%</div>
            <small class="text-light">Answered</small>
          </div>
        </div>
        <div class="hstack">
          <div style="flex: 1">
            <div class="trend-num">{{ fmtMMSS(stats?.avg_talk_seconds ?? 0) }}</div>
            <small class="text-light">Avg talk</small>
          </div>
          <div style="flex: 1">
            <div class="trend-num" :style="{ color: (stats?.abandoned_today ?? 0) > 0 ? 'var(--warning)' : undefined }">
              {{ stats?.abandoned_today ?? 0 }}
            </div>
            <small class="text-light">{{ abandonedLabel }}</small>
          </div>
        </div>
      </div>
      <div class="trend-divider"></div>
      <div style="flex: 1 1 auto; min-width: 0">
        <MiniBarChart v-if="stats" :buckets="stats.hourly" />
      </div>
    </div>

    <!-- Headline numbers -->
    <div class="row">
      <KpiCard class="col-3" :value="queues.on_call" label="On call" :sub="`${calls.length} incl. IVR/ringing`" />
      <KpiCard class="col-3" :value="waitingNow" label="Waiting now" :tone="waitingNow > 0 ? 'danger' : undefined">
        <small v-if="waitingNow" class="text-lighter">longest <span style="color: var(--danger)">{{ fmtMMSS(longestNow) }}</span></small>
        <small v-else class="text-lighter">no queue</small>
      </KpiCard>
      <KpiCard class="col-3" :value="stats?.sla_breaches_today ?? 0" label="SLA breaches" :tone="(stats?.sla_breaches_today ?? 0) > 0 ? 'danger' : undefined">
        <small v-if="breachingNow > 0"><strong style="color: var(--danger)">{{ breachingNow }} breaching now</strong></small>
        <small v-else class="text-lighter">none breaching now</small>
      </KpiCard>
      <KpiCard class="col-3" :value="fmtMMSS(stats?.avg_queue_wait_seconds ?? 0)" label="Avg queue wait" :sub="slaLimit ? `SLA limit ${fmtMMSS(slaLimit)}` : 'no SLA limit'" />
    </div>

    <TeamBoard :teams="teams" :now-ms="now" :team-link="teamLink" />

    <!-- Main row: live calls | agents -->
    <div class="dash-main">
      <Panel class="live-calls-panel">
        <template #title>Live calls</template>
        <template #actions>
          <span class="hstack gap-2">
            <LevelMeter v-if="hasTalking" active />
            <span class="hstack gap-1" role="group" aria-label="Filter live calls">
              <button
                v-for="f in callFilters"
                :key="f.key"
                type="button"
                class="small"
                :class="{ outline: callFilter !== f.key }"
                :aria-pressed="callFilter === f.key"
                @click="callFilter = f.key"
              >
                {{ f.label }}
              </button>
            </span>
          </span>
        </template>
        <div class="scroll-max" style="--max-h: 440px">
          <table class="live-calls">
            <thead>
              <tr>
                <th>Caller</th>
                <th>Team</th>
                <th>Agent</th>
                <th>Status</th>
                <th>Time</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="!shownCalls.length">
                <td colspan="6" class="list-empty"><small>No calls</small></td>
              </tr>
              <tr v-for="c in shownCalls" :key="c.id">
                <td class="mono">{{ callerLabel(c) }}</td>
                <td>
                  <template v-if="c.queue_team">{{ c.queue_team }}</template>
                  <span v-else class="text-lighter">—</span>
                </td>
                <td>
                  <template v-if="ringingLabel(c)">
                    {{ ringingLabel(c) }}
                  </template>
                  <template v-else-if="c.agent_name">{{ c.agent_name }}</template>
                  <span v-else class="text-lighter">—</span>
                </td>
                <td>
                  <span class="hstack gap-1">
                    <span class="badge" :data-variant="liveCallBadge(c).variant">{{ liveCallBadge(c).text }}</span>
                    <span v-if="callSlaBadge(c, now)" class="badge" :data-variant="callSlaBadge(c, now)!.variant">{{
                      callSlaBadge(c, now)!.text
                    }}</span>
                  </span>
                </td>
                <td class="mono">
                  <span
                    :style="callSlaBadge(c, now) ? { color: `var(--${callSlaBadge(c, now)!.variant})` } : undefined"
                    >{{ fmtMMSS(liveCallSecs(c, now)) }}</span
                  >
                </td>
                <td class="align-right">
                  <!-- Supervisor controls: any call with a media room (web, phone,
                       WhatsApp; calls placed over ESL have none). Only ONE supervise
                       session is supported at a time (the `active` ref, not per-row state). -->
                  <span v-if="c.room_id && canSupervise(c)" class="hstack gap-1 justify-end">
                    <span v-if="c.supervised && active?.callId !== c.id" class="text-lighter" :title="'Supervised by ' + c.supervised"
                      >🎧 {{ c.supervised }}</span
                    >
                    <button
                      v-if="active?.callId !== c.id"
                      type="button"
                      class="small outline"
                      @click="startSupervise(c)"
                    >
                      Listen
                    </button>
                    <template v-else>
                      <button
                        v-for="m in (['monitor', 'whisper', 'barge'] as const)"
                        :key="m"
                        type="button"
                        class="small"
                        :class="{ outline: active.mode !== m }"
                        :aria-pressed="active.mode === m"
                        @click="setMode(m)"
                      >
                        {{ SUPERVISE_LABELS[m] }}
                      </button>
                      <button type="button" class="small outline" data-variant="danger" @click="stopSupervise()">
                        Stop
                      </button>
                    </template>
                  </span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </Panel>

      <AgentBoard :agents="agents" :teams="teams" :calls="calls" :now-ms="now" />
    </div>
  </template>
</template>

<style scoped>
/* Structural + typographic treatments Oat has no utility for — colours and
   spacing all come from tokens, nothing hardcoded. */
.trend-strip { display: flex; align-items: center; gap: 1.5rem; }
.trend-num { font-size: 1.25rem; font-weight: 600; font-variant-numeric: tabular-nums; }
.trend-label { font-size: var(--text-8); color: var(--muted-foreground); margin-top: 0.25rem; }
.trend-divider { width: 1px; align-self: stretch; background: var(--border); }

.dash-main { display: grid; grid-template-columns: 1.6fr 1fr; gap: 1rem; align-items: start; }
@media (max-width: 900px) {
  .dash-main { grid-template-columns: 1fr; }
}

/* Live calls panel: sizes follow the live-dashboard mock. */
.live-calls-panel :deep(.panel-head) { height: auto; padding: 12px 16px; }
.live-calls-panel :deep(.panel-title) { font-size: 14px; font-weight: 600; line-height: 1.45; }
.live-calls th {
  font-size: 12px;
  font-weight: 500;
  line-height: 1.45;
  color: var(--muted-foreground);
  text-align: left;
  white-space: nowrap;
  padding: 8px 16px;
  border-bottom: 1px solid var(--border);
}
.live-calls td { font-size: 14px; line-height: 1.45; padding: 9px 16px; vertical-align: middle; }
.live-calls .badge { font-size: 12px; font-weight: 400; line-height: 1.45; padding: 1px 8px; border-radius: 999px; }

.scroll-max { max-height: var(--max-h); overflow-y: auto; }
.list-empty { padding: 2rem 1.25rem; text-align: center; color: var(--faint-foreground); }

.agent-row {
  display: flex;
  align-items: center;
  gap: 0.625rem;
  padding: 0.5rem 1rem;
  font-size: var(--text-8);
  border-bottom: 1px solid var(--border);
}
.agent-row:last-child { border-bottom: none; }

</style>
