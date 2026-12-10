<script setup lang="ts">
import { ref, computed, watch, onMounted, onUnmounted } from "vue";
import { useRoute, useRouter } from "vue-router";
import { api } from "../api/client";
import { auth } from "../stores/auth";
import { errMessage } from "../lib/errors";
import { toast } from "../lib/toast";
import { confirmDialog } from "../lib/confirm";
import { callStatusTone } from "../lib/status";
import { fmtTalk, memberTone } from "../lib/me";
import {
  TEAM_PAGE_SIZE,
  TEAM_CALLS_CAP,
  filterMembers,
  filterCalls,
  callDispositions,
  callStatuses,
  pageSlice,
  liveSeconds,
  fmtClock,
} from "../lib/teamPage";
import { SupervisorSession, type SuperviseMode } from "../lib/supervisor";
import type { Call } from "../api/types";
import { UserPlus } from "lucide-vue-next";
import { Badge, Button, CallsTable, Modal, Pagination, Select, Tabs, TextField } from "../components/ui";

interface Member {
  user_id: string;
  sip_username: string;
  display_name?: string;
  is_manager: boolean;
  status: string;
}
interface Team {
  name: string;
  is_manager: boolean;
  queue: { waiting: number };
  members: Member[];
  stats?: { offered: number; answered: number; abandoned: number; avg_wait_seconds: number };
  calls?: Call[];
}
interface Candidate {
  id: string;
  display_name?: string;
  sip_username: string;
}

const route = useRoute();
const router = useRouter();
const name = computed(() => String(route.params.name));
const seesAll = computed(() => auth.seesAllTeams());

const team = ref<Team | null>(null);
const notFound = ref(false);
const teamNames = ref<string[]>([]);
// Guards async callbacks that resolve after the view (or the team) is gone.
let unmounted = false;
let poll: ReturnType<typeof setInterval> | undefined;

async function load() {
  const requested = name.value;
  try {
    const t = await api.get<Team>(`/v1/my-teams/${encodeURIComponent(requested)}`);
    if (unmounted || requested !== name.value) return;
    team.value = t;
    notFound.value = false;
  } catch (e) {
    if (unmounted || requested !== name.value) return;
    // 404 also covers "not yours": the backend hides team names.
    if ((e as { status?: number })?.status === 404) notFound.value = true;
  }
}

const manages = computed(() => !!team.value?.stats);
const liveCalls = computed(() =>
  (team.value?.calls ?? []).filter((c) => c.status === "ringing" || c.status === "answered"),
);

// Today's numbers as one strip; "Waiting now" lights up while callers queue.
const statCells = computed<{ label: string; value: string | number; live?: boolean }[]>(() => {
  const t = team.value;
  if (!t?.stats) return [];
  return [
    { label: "Offered today", value: t.stats.offered },
    { label: "Answered", value: t.stats.answered },
    { label: "Abandoned", value: t.stats.abandoned },
    { label: "Avg wait", value: fmtTalk(t.stats.avg_wait_seconds) },
    { label: "Waiting now", value: t.queue.waiting, live: t.queue.waiting > 0 },
  ];
});

// --- tabs ------------------------------------------------------------------
// The page loads every member and today's calls in one poll, so search and
// paging are done here in the browser; this state lives outside `team` so the
// 5 s refresh never resets what the manager is looking at.
type TabKey = "live" | "members" | "calls";
const tab = ref<TabKey>("live");
const tabs = computed(() => [
  { value: "live", label: `Live (${liveCalls.value.length})` },
  { value: "members", label: `Members (${team.value?.members.length ?? 0})` },
  { value: "calls", label: `Calls today (${team.value?.calls?.length ?? 0})` },
]);
// A plain member has no live calls or call log, only the member list.
const shown = computed<TabKey>(() => (manages.value ? tab.value : "members"));

// Ticks the live calls' running clocks between polls.
const now = ref(Date.now());
let clock: ReturnType<typeof setInterval> | undefined;

const memberQ = ref("");
const memberPage = ref(1);
const membersFound = computed(() => filterMembers(team.value?.members ?? [], memberQ.value));
const membersShown = computed(() => pageSlice(membersFound.value, memberPage.value, TEAM_PAGE_SIZE));
watch(memberQ, () => (memberPage.value = 1));

const callQ = ref("");
const callStatus = ref("");
const callDisp = ref("");
const callPage = ref(1);
const callsFound = computed(() =>
  filterCalls(team.value?.calls ?? [], { q: callQ.value, status: callStatus.value, disposition: callDisp.value }),
);
const callsShown = computed(() => pageSlice(callsFound.value, callPage.value, TEAM_PAGE_SIZE));
watch([callQ, callStatus, callDisp], () => (callPage.value = 1));
const statusOptions = computed(() => [
  { value: "", label: "All statuses" },
  ...callStatuses(team.value?.calls ?? []).map((v) => ({ value: v, label: v })),
]);
const dispOptions = computed(() => [
  { value: "", label: "All dispositions" },
  ...callDispositions(team.value?.calls ?? []).map((d) => ({ value: d.id, label: d.name })),
]);
const callsCapped = computed(() => (team.value?.calls?.length ?? 0) >= TEAM_CALLS_CAP);

// --- members ---------------------------------------------------------------
const candidates = ref<Candidate[]>([]);
const pickerOpen = ref(false);
const pickerQ = ref("");
const adding = ref("");
const candidatesFound = computed(() => filterMembers(candidates.value, pickerQ.value));
function openPicker() {
  pickerQ.value = "";
  pickerOpen.value = true;
  loadCandidates();
}
async function loadCandidates() {
  if (!manages.value) return;
  const requested = name.value;
  try {
    const list = await api.get<Candidate[]>(`/v1/my-teams/${encodeURIComponent(requested)}/candidates`);
    if (!unmounted && requested === name.value) candidates.value = list;
  } catch {
    /* picker stays as it was */
  }
}

// The picker stays open after an add so several people can be added in a row.
async function addMember(c: Candidate) {
  if (adding.value) return;
  adding.value = c.id;
  try {
    await api.post(`/v1/my-teams/${encodeURIComponent(name.value)}/members`, { user_id: c.id });
    toast.success(`Added ${c.display_name || c.sip_username}`);
    await Promise.all([load(), loadCandidates()]);
  } catch (e) {
    toast.error(errMessage(e, "could not add member"));
  } finally {
    adding.value = "";
  }
}
async function removeMember(m: Member) {
  if (!(await confirmDialog(`Remove ${m.display_name || m.sip_username} from ${name.value}?`))) return;
  try {
    await api.del(`/v1/my-teams/${encodeURIComponent(name.value)}/members/${m.user_id}`);
    await Promise.all([load(), loadCandidates()]);
  } catch (e) {
    toast.error(errMessage(e, "could not remove member"));
  }
}
async function setManager(m: Member, v: boolean) {
  try {
    await api.put(`/v1/my-teams/${encodeURIComponent(name.value)}/members/${m.user_id}/manager`, { is_manager: v });
    await load();
  } catch (e) {
    toast.error(errMessage(e, "could not change manager flag"));
  }
}

// --- supervise (one session at a time, like the dashboard) ------------------
const active = ref<{ callId: string; mode: SuperviseMode; session: SupervisorSession } | null>(null);
const LABELS: Record<SuperviseMode, string> = { monitor: "Monitor", whisper: "Whisper", barge: "Barge" };

// Bumped by every start/stop/reset/unmount so a connect that resolves after
// any of them hangs its own session up instead of orphaning it.
let superviseGen = 0;
// The session currently connecting, so stopSupervise can cancel it.
let pending: SupervisorSession | undefined;

async function startSupervise(c: Call) {
  stopSupervise();
  const gen = superviseGen;
  let session: SupervisorSession | undefined;
  try {
    const creds = await api.supervise(c.id);
    if (gen !== superviseGen || unmounted) return;
    session = new SupervisorSession(creds.gateway_url, creds.room, creds.token, creds.ice_servers || []);
    pending = session;
    session.onClose = (reason) => {
      if (active.value?.session === session) active.value = null;
      if (reason) toast.error(reason);
    };
    await session.connect("monitor");
    if (pending === session) pending = undefined;
    if (gen !== superviseGen || unmounted) {
      session.hangup();
      return;
    }
    active.value = { callId: c.id, mode: "monitor", session };
  } catch (e) {
    // A failed connect leaves a half-open session: hang it up so it can't
    // linger in the room, and stay quiet if the user has moved on.
    if (session) {
      session.hangup();
      if (pending === session) pending = undefined;
    }
    if (gen !== superviseGen || unmounted) return;
    toast.error(errMessage(e, "Could not start supervising this call"));
  }
}
function setMode(mode: SuperviseMode) {
  if (!active.value) return;
  active.value.session.setMode(mode);
  active.value.mode = mode;
}
function stopSupervise() {
  superviseGen++;
  pending?.hangup();
  pending = undefined;
  active.value?.session.hangup();
  active.value = null;
}

function who(c: Call) {
  return c.client_ref || c.from_number;
}

// --- lifecycle ---------------------------------------------------------------
function reset() {
  stopSupervise();
  team.value = null;
  notFound.value = false;
  candidates.value = [];
  pickerOpen.value = false;
  pickerQ.value = "";
  tab.value = "live";
  memberQ.value = "";
  memberPage.value = 1;
  callQ.value = "";
  callStatus.value = "";
  callDisp.value = "";
  callPage.value = 1;
  load().then(loadCandidates);
}
watch(name, reset);

function goTeam(v: string) {
  if (v && v !== name.value) router.push({ name: "my-team", params: { name: v } });
}

onMounted(async () => {
  api
    .get<{ name: string }[]>("/v1/my-teams")
    .then((l) => !unmounted && (teamNames.value = l.map((t) => t.name)))
    .catch(() => {});
  await load();
  if (unmounted) return;
  loadCandidates();
  poll = setInterval(load, 5000);
  clock = setInterval(() => (now.value = Date.now()), 1000);
});
onUnmounted(() => {
  unmounted = true;
  clearInterval(poll);
  clearInterval(clock);
  stopSupervise();
});
</script>

<template>
  <div class="view">
    <div class="row-between">
      <h1 class="page-title">{{ name }}</h1>
      <div v-if="seesAll && teamNames.length > 1" style="min-width: 12rem">
        <Select
          :model-value="name"
          :options="teamNames.map((n) => ({ value: n, label: n }))"
          @update:model-value="goTeam"
        />
      </div>
    </div>

    <p v-if="notFound" class="text-lighter">Team not found.</p>
    <p v-else-if="!team" class="text-lighter">Loading…</p>

    <template v-else>
      <div v-if="team.stats" class="card" style="padding: 0">
        <div class="hstack" style="gap: 0; flex-wrap: nowrap">
          <div
            v-for="(s, i) in statCells"
            :key="s.label"
            :style="{ flex: 1, padding: '0.75rem 1rem', borderLeft: i ? '1px solid var(--border)' : undefined }"
          >
            <div
              :style="{
                fontSize: '1.5rem',
                fontWeight: 600,
                fontVariantNumeric: 'tabular-nums',
                color: s.live ? 'var(--color-live)' : undefined,
              }"
            >
              {{ s.value }}
            </div>
            <small class="text-light">{{ s.label }}</small>
          </div>
        </div>
      </div>

      <div v-if="manages">
        <Tabs :model-value="tab" :tabs="tabs" @update:model-value="(v) => (tab = v as TabKey)" />
      </div>

      <!-- Live -->
      <div v-if="shown === 'live'" class="card" style="padding: 0">
        <div class="table">
          <table>
            <thead>
              <tr>
                <th>Status</th>
                <th>Caller</th>
                <th>Agent</th>
                <th>Duration</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="c in liveCalls" :key="c.id">
                <td><Badge :tone="callStatusTone(c.status)">{{ c.status }}</Badge></td>
                <td class="mono">{{ who(c) }}</td>
                <td>{{ c.agent_name || "—" }}</td>
                <td class="mono">{{ fmtClock(liveSeconds(c, now)) }}</td>
                <td class="align-right">
                  <span v-if="c.room_id" class="hstack" style="justify-content: flex-end; gap: 0.375rem">
                    <Button v-if="active?.callId !== c.id" size="sm" variant="secondary" @click="startSupervise(c)">
                      Listen
                    </Button>
                    <template v-else>
                      <Button
                        v-for="m in (['monitor', 'whisper', 'barge'] as const)"
                        :key="m"
                        size="sm"
                        :variant="active.mode === m ? 'primary' : 'secondary'"
                        @click="setMode(m)"
                      >
                        {{ LABELS[m] }}
                      </Button>
                      <Button size="sm" variant="danger" @click="stopSupervise()">Stop</Button>
                    </template>
                  </span>
                </td>
              </tr>
              <tr v-if="liveCalls.length === 0">
                <td colspan="5" class="align-center text-lighter">No live calls</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Members -->
      <div v-else-if="shown === 'members'" class="card" style="padding: 0">
        <div class="hstack" style="padding: 0.75rem 1rem; border-bottom: 1px solid var(--border)">
          <TextField
            v-model="memberQ"
            type="search"
            placeholder="Search members by name or username"
            aria-label="Search members by name or username"
            style="min-width: 22rem"
          />
          <span style="flex: 1"></span>
          <Button v-if="manages" @click="openPicker"><UserPlus :size="16" /> Add member</Button>
        </div>
        <div class="table">
          <table>
            <thead>
              <tr>
                <th>Member</th>
                <th>Status</th>
                <th v-if="seesAll">Manager</th>
                <th v-if="manages"></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="m in membersShown.items" :key="m.user_id">
                <td>
                  {{ m.display_name || m.sip_username }}
                  <Badge v-if="m.is_manager" tone="neutral">manager</Badge>
                  <div v-if="m.display_name"><small class="text-light">{{ m.sip_username }}</small></div>
                </td>
                <td><Badge :tone="memberTone(m.status)">{{ m.status }}</Badge></td>
                <td v-if="seesAll">
                  <label>
                    <input type="checkbox" :checked="m.is_manager" @change="setManager(m, ($event.target as HTMLInputElement).checked)" />
                    Manager
                  </label>
                </td>
                <td v-if="manages" class="align-right">
                  <Button v-if="!m.is_manager || seesAll" size="sm" variant="danger" @click="removeMember(m)">Remove</Button>
                </td>
              </tr>
              <tr v-if="membersFound.length === 0">
                <td :colspan="2 + (seesAll ? 1 : 0) + (manages ? 1 : 0)" class="align-center text-lighter">
                  {{ team.members.length === 0 ? "No members" : "No members match your search" }}
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <Pagination
          :page="membersShown.page"
          :page-size="TEAM_PAGE_SIZE"
          :total="membersFound.length"
          label="members"
          @update:page="(n) => (memberPage = n)"
        />
      </div>

      <!-- Calls today -->
      <div v-else class="card" style="padding: 0">
        <div class="hstack" style="padding: 0.75rem 1rem; border-bottom: 1px solid var(--border)">
          <TextField
            v-model="callQ"
            type="search"
            placeholder="Search phone number, client ref, agent or call ID"
            aria-label="Search today's calls by phone number, client ref, agent or call ID"
            style="min-width: 22rem"
          />
          <Select v-model="callStatus" :options="statusOptions" aria-label="Status" />
          <Select v-model="callDisp" :options="dispOptions" aria-label="Disposition" />
          <span style="flex: 1"></span>
          <small v-if="callQ || callStatus || callDisp" class="text-light">
            {{ callsFound.length }} of {{ team.calls?.length ?? 0 }}
          </small>
        </div>
        <p v-if="callsCapped" class="text-light" style="padding: 0.5rem 1rem; margin: 0">
          Showing the latest {{ TEAM_CALLS_CAP }} calls of today; older ones are not listed.
        </p>
        <CallsTable :calls="callsShown.items" />
        <Pagination
          :page="callsShown.page"
          :page-size="TEAM_PAGE_SIZE"
          :total="callsFound.length"
          label="calls"
          @update:page="(n) => (callPage = n)"
        />
      </div>

      <Modal v-model:open="pickerOpen" :title="`Add member to ${name}`">
        <div class="vstack">
          <TextField
            v-model="pickerQ"
            type="search"
            placeholder="Search users by name or username"
            aria-label="Search users to add"
          />
          <div style="max-height: 20rem; overflow: auto">
            <div
              v-for="c in candidatesFound"
              :key="c.id"
              class="row-between"
              style="padding: 0.375rem 0; border-bottom: 1px solid var(--border)"
            >
              <span>
                {{ c.display_name || c.sip_username }}
                <div v-if="c.display_name"><small class="text-light">{{ c.sip_username }}</small></div>
              </span>
              <Button size="sm" variant="secondary" :disabled="!!adding" @click="addMember(c)">Add</Button>
            </div>
            <p v-if="candidatesFound.length === 0" class="text-lighter align-center">
              {{ candidates.length === 0 ? "Everyone is already in this team." : "No users match your search" }}
            </p>
          </div>
        </div>
        <template #footer>
          <Button variant="ghost" @click="pickerOpen = false">Done</Button>
        </template>
      </Modal>
    </template>
  </div>
</template>
