// Package queries is Tring's single SQL catalog. Every statement both
// binaries run lives in queries.sql under a `-- name: <tag>` header (the
// goyesql/listmonk convention) and is bound at startup to a `query:"<tag>"`
// field on Queries. Centralizing SQL keeps it auditable in one place and
// lets query changes be diffed without wading through Go.
//
// pgx caches prepared statements per connection automatically, so referencing
// these strings by name costs nothing at runtime — the win is organizational.
package queries

import (
	"fmt"
	"reflect"
	"strings"

	tring "github.com/shridarpatil/tring"
)

// sqlFile is the raw catalog, embedded at the repo root (go:embed can't reach
// a parent dir, so the embed lives there — see the root tring package).
var sqlFile = tring.QueriesSQL

// Queries is the typed handle to every named statement in queries.sql. Each
// field's `query:"<tag>"` struct tag binds it to a `-- name: <tag>` block.
// The api and gateway roles share this one struct; fields are grouped by the
// domain (and owning role) they serve.
type Queries struct {
	CampaignRunningSlots string `query:"campaign-running-slots"`
	CampaignWebhookOwned string `query:"campaign-webhook-owned"`
	CampaignRecentStarts string `query:"campaign-recent-starts"`
	CampaignStartAt      string `query:"campaign-start-at"`
	CampaignRecoverCall  string `query:"campaign-recover-call"`
	CampaignMetrics      string `query:"campaign-metrics"`

	// Campaigns: durable scheduling and gateway attempt ownership.
	CampaignCreate           string `query:"campaign-create"`
	CampaignGet              string `query:"campaign-get"`
	CampaignLock             string `query:"campaign-lock"`
	CampaignList             string `query:"campaign-list"`
	CampaignCount            string `query:"campaign-count"`
	CampaignUpdate           string `query:"campaign-update"`
	CampaignPrepare          string `query:"campaign-prepare"`
	CampaignState            string `query:"campaign-state"`
	CampaignCounts           string `query:"campaign-counts"`
	CampaignImport           string `query:"campaign-import"`
	CampaignRecipients       string `query:"campaign-recipients"`
	CampaignRecipientCount   string `query:"campaign-recipient-count"`
	CampaignAttempts         string `query:"campaign-attempts"`
	CampaignAttemptCount     string `query:"campaign-attempt-count"`
	CampaignAttemptGet       string `query:"campaign-attempt-get"`
	CampaignAttemptCreate    string `query:"campaign-attempt-create"`
	CampaignAttemptClaim     string `query:"campaign-attempt-claim"`
	CampaignAttemptCall      string `query:"campaign-attempt-call"`
	CampaignAttemptAnswered  string `query:"campaign-attempt-answered"`
	CampaignHeartbeat        string `query:"campaign-heartbeat"`
	CampaignAttemptFinish    string `query:"campaign-attempt-finish"`
	CampaignRecipientFinish  string `query:"campaign-recipient-finish"`
	CampaignCancelQueued     string `query:"campaign-cancel-queued"`
	CampaignCancelRecipients string `query:"campaign-cancel-recipients"`
	CampaignWorkerLock       string `query:"campaign-worker-lock"`
	CampaignTenants          string `query:"campaign-tenants"`
	CampaignHasWork          string `query:"campaign-has-work"`
	CampaignDue              string `query:"campaign-due"`
	CampaignSlots            string `query:"campaign-slots"`
	CampaignLiveCalls        string `query:"campaign-live-calls"`
	CampaignOwnSlots         string `query:"campaign-own-slots"`
	CampaignNextRecipient    string `query:"campaign-next-recipient"`
	CampaignReserveRecipient string `query:"campaign-reserve-recipient"`
	CampaignDispatchAt       string `query:"campaign-dispatch-at"`
	CampaignQueued           string `query:"campaign-queued"`
	CampaignStale            string `query:"campaign-stale"`
	CampaignComplete         string `query:"campaign-complete"`

	// ---- api: agents ----
	CreateAgent          string `query:"create-agent"`
	ListAgents           string `query:"list-agents"`
	GetAgent             string `query:"get-agent"`
	SetAgentAvailability string `query:"set-agent-availability"`
	GetAgentAvailability string `query:"get-agent-availability"` // gateway: Away badge on connect
	GetAgentMaskRole     string `query:"get-agent-mask-role"`    // gateway: masked caller number on ring

	// ---- api: teams (GetTeam + ListTeamAgentSips also used by orchestrator) ----
	CreateTeam               string `query:"create-team"`
	ListTeams                string `query:"list-teams"`
	ListTeamNames            string `query:"list-team-names"`
	GetTeam                  string `query:"get-team"`
	UpdateTeam               string `query:"update-team"`
	DeleteTeam               string `query:"delete-team"`
	ListTeamAgents           string `query:"list-team-agents"`
	AddTeamAgent             string `query:"add-team-agent"`
	RemoveTeamAgent          string `query:"remove-team-agent"`
	ListTeamAgentSips        string `query:"list-team-agent-sips"`
	ListTeamLiveConfig       string `query:"list-team-live-config"`
	ListTeamAgentStatus      string `query:"list-team-agent-status"`
	InsertQueueStint         string `query:"insert-queue-stint"`
	EndQueueStint            string `query:"end-queue-stint"`
	ListOpenStints           string `query:"list-open-stints"`
	CountBreachesTodayByTeam string `query:"count-breaches-today-by-team"`

	// ---- api: numbers ----
	CreateNumber             string `query:"create-number"`
	GetNumberForUpdate       string `query:"get-number-for-update"`
	CountOtherActiveOutbound string `query:"count-other-active-outbound"`
	UpdateNumber             string `query:"update-number"`
	DeleteNumber             string `query:"delete-number"`
	ListNumbers              string `query:"list-numbers"`

	// ---- api: tenants ----
	UpdateTenant             string `query:"update-tenant"`
	GetTenantAudio           string `query:"get-tenant-audio"`
	GetTenantSettings        string `query:"get-tenant-settings"`
	GetTenantRecordCalls     string `query:"get-tenant-record-calls"`
	GetTenantS3              string `query:"get-tenant-s3"`
	UpdateTenantS3           string `query:"update-tenant-s3"`
	ClearTenantS3Keys        string `query:"clear-tenant-s3-keys"`
	GetTenantMaxCallSeconds  string `query:"get-tenant-max-call-seconds"`
	GetTenantTransferTimeout string `query:"get-tenant-transfer-timeout"`
	GetTenantMaskNumbers     string `query:"get-tenant-mask-numbers"`

	// ---- api: audio library (sound assets) ----
	CreateAudio string `query:"create-audio"`
	ListAudio   string `query:"list-audio"`
	GetAudio    string `query:"get-audio"`
	DeleteAudio string `query:"delete-audio"`

	// ---- audio files: the bytes behind every sound (internal/audiostore) ----
	PutAudioFile    string `query:"put-audio-file"`
	AudioFileExists string `query:"audio-file-exists"`
	GetAudioFile    string `query:"get-audio-file"`
	DeleteAudioFile string `query:"delete-audio-file"`

	// ---- jobs the api runs once per install ----
	OneTimeTaskDone     string `query:"one-time-task-done"`
	MarkOneTimeTaskDone string `query:"mark-one-time-task-done"`

	// ---- api: dashboard live stats ----
	CountActiveAgentCalls string `query:"count-active-agent-calls"`
	StatsToday            string `query:"stats-today"`
	StatsHourly           string `query:"stats-hourly"`
	StatsQueueToday       string `query:"stats-queue-today"`

	// ---- api: calls ----
	GetAgentSipUsername     string `query:"get-agent-sip-username"`
	CreateCallOutbound      string `query:"create-call-outbound"`
	CreateCallInbound       string `query:"create-call-inbound"`
	CreateCallMissed        string `query:"create-call-missed"`
	SetCallIVRPath          string `query:"set-call-ivr-path"`
	SetCallAgentID          string `query:"set-call-agent-id"`
	InsertCallEvent         string `query:"insert-call-event"`
	ListCallEvents          string `query:"list-call-events"`
	GetCallControlLeg       string `query:"get-call-control-leg"`
	GetAgentActiveCallLeg   string `query:"get-agent-active-call-leg"`
	GetAgentActiveCallRoom  string `query:"get-agent-active-call-room"`
	SetCallRecording        string `query:"set-call-recording"`
	GetCallRecording        string `query:"get-call-recording"`
	SetCallRecordingS3      string `query:"set-call-recording-s3"`
	GetAgentBySIP           string `query:"get-agent-by-sip"`
	GetSuperviseTarget      string `query:"get-supervise-target"`
	CallInTeams             string `query:"call-in-teams"`
	CreateSupervisorSession string `query:"create-supervisor-session"`
	EndSupervisorSession    string `query:"end-supervisor-session"`

	CreateAPIKey        string `query:"create-api-key"`
	ListAPIKeys         string `query:"list-api-keys"`
	RevokeAPIKey        string `query:"revoke-api-key"`
	ResolveAPIKeyTenant string `query:"resolve-api-key-tenant"`
	TouchAPIKey         string `query:"touch-api-key"`
	GetCall             string `query:"get-call"`
	ListCalls           string `query:"list-calls"`
	ListActiveCalls     string `query:"list-active-calls"`
	CountCalls          string `query:"count-calls"`

	// ---- api: mod_xml_curl directory (/fs) ----

	// ---- api: console auth ----
	GetUserByEmail      string `query:"get-user-by-email"`
	GetConsolePrincipal string `query:"get-console-principal"`
	GetTenant           string `query:"get-tenant"`

	// ---- api: /v1/users (admin) ----
	ListUsers       string `query:"list-users"`
	GetUser         string `query:"get-user"`
	CreateUser      string `query:"create-user"`
	UpdateUser      string `query:"update-user"`
	ClearUserLogin  string `query:"clear-user-login"`
	RenameUserSip   string `query:"rename-user-sip"`
	UserOnCall      string `query:"user-on-call"`
	FlowsByAgentSip string `query:"flows-by-agent-sip"`
	DeleteUser      string `query:"delete-user"`

	// ---- api: /v1/sso-providers (admin) + SSO routing ----
	ListSSOProviders         string `query:"list-sso-providers"`
	GetSSOProvider           string `query:"get-sso-provider"`
	CreateSSOProvider        string `query:"create-sso-provider"`
	UpdateSSOProvider        string `query:"update-sso-provider"`
	DeleteSSOProvider        string `query:"delete-sso-provider"`
	DeleteSSOProviderDomains string `query:"delete-sso-provider-domains"`
	InsertSSOProviderDomain  string `query:"insert-sso-provider-domain"`
	GetSSODomain             string `query:"get-sso-domain"`
	GetSingleSSOProvider     string `query:"get-single-sso-provider"`

	// ---- api: /v1/me ----
	GetUserPasswordHash string `query:"get-user-password-hash"`
	SetUserPassword     string `query:"set-user-password"`
	RevokeUserSessions  string `query:"revoke-user-sessions"`
	GetMeStatsToday     string `query:"get-me-stats-today"`
	GetMeStats7d        string `query:"get-me-stats-7d"`
	ListMyCalls         string `query:"list-my-calls"`
	CountMyCalls        string `query:"count-my-calls"`
	IsMyCall            string `query:"is-my-call"`

	// ---- api: /v1/me/dashboard (role-scoped dashboard snapshot) ----
	ListActiveCallsScoped string `query:"list-active-calls-scoped"`
	StatsMeToday          string `query:"stats-me-today"`
	StatsMeHourly         string `query:"stats-me-hourly"`

	// ---- api: /v1/my-teams + gateway team attribution ----
	SetCallTeam               string `query:"set-call-team"`
	ListTeamMemberships       string `query:"list-team-memberships"`
	ListTeamCandidates        string `query:"list-team-candidates"`
	ListTeamCallsToday        string `query:"list-team-calls-today"`
	TeamStatsToday            string `query:"team-stats-today"`
	SetTeamAgentManager       string `query:"set-team-agent-manager"`
	RemoveTeamAgentNonManager string `query:"remove-team-agent-nonmanager"`
	GetTeamMemberManager      string `query:"get-team-member-manager"`

	// ---- api: guest web-calling ----
	FlowUsable        string `query:"flow-usable"`
	GetGuestConfig    string `query:"get-guest-config"`
	UpdateDefaultFlow string `query:"update-default-flow"`

	// ---- api: flows ----
	CreateFlow             string `query:"create-flow"`
	ListFlows              string `query:"list-flows"`
	ListFlowsPage          string `query:"list-flows-page"`
	CountFlows             string `query:"count-flows"`
	GetFlow                string `query:"get-flow"`
	UpdateFlow             string `query:"update-flow"`
	DeleteFlow             string `query:"delete-flow"`
	ListFlowInboundNumbers string `query:"list-flow-inbound-numbers"`
	GetFlowDefinition      string `query:"get-flow-definition"`

	// ---- api: webhooks ----
	CreateWebhook           string `query:"create-webhook"`
	ListWebhooks            string `query:"list-webhooks"`
	UpdateWebhook           string `query:"update-webhook"`
	DeleteWebhook           string `query:"delete-webhook"`
	RegenerateWebhookSecret string `query:"regenerate-webhook-secret"`
	GetWebhookOwner         string `query:"get-webhook-owner"`
	ListWebhookDeliveries   string `query:"list-webhook-deliveries"`

	// ---- api: trunks ----
	ListActiveTrunks     string `query:"list-active-trunks"`
	CreateTrunk          string `query:"create-trunk"`
	ListTrunks           string `query:"list-trunks"`
	GetTrunk             string `query:"get-trunk"`
	UpdateTrunk          string `query:"update-trunk"`
	DeleteTrunk          string `query:"delete-trunk"`
	SelectOutboundTrunks string `query:"select-outbound-trunks"`

	// ---- api startup: SIP password encryption at rest (api/secrets.go) ----
	CountStoredSecrets        string `query:"count-stored-secrets"`
	CountSealedS3Secrets      string `query:"count-sealed-s3-secrets"`
	ListPlaintextTrunkSecrets string `query:"list-plaintext-trunk-secrets"`
	SetTrunkSecret            string `query:"set-trunk-secret"`

	// ---- call wrap-up ----
	GetTeamWrapUp               string `query:"get-team-wrap-up"`
	GetTenantWrapUp             string `query:"get-tenant-wrap-up"`
	CreateDisposition           string `query:"create-disposition"`
	ListDispositions            string `query:"list-dispositions"`
	UpdateDisposition           string `query:"update-disposition"`
	CreateCallTag               string `query:"create-call-tag"`
	ListCallTags                string `query:"list-call-tags"`
	UpdateCallTag               string `query:"update-call-tag"`
	DeleteDispositionTeams      string `query:"delete-disposition-teams"`
	InsertDispositionTeam       string `query:"insert-disposition-team"`
	DeleteCallTagTeams          string `query:"delete-call-tag-teams"`
	InsertCallTagTeam           string `query:"insert-call-tag-team"`
	ListWrapUpDispositions      string `query:"list-wrap-up-dispositions"`
	ListWrapUpCallTags          string `query:"list-wrap-up-call-tags"`
	ArchiveTeamOnlyDispositions string `query:"archive-team-only-dispositions"`
	ArchiveTeamOnlyCallTags     string `query:"archive-team-only-call-tags"`
	FirstUnknownTeam            string `query:"first-unknown-team"`
	BeginCallWrapUp             string `query:"begin-call-wrap-up"`
	TimeoutCallWrapUp           string `query:"timeout-call-wrap-up"`
	TimeoutDueWrapUps           string `query:"timeout-due-wrap-ups"`
	GetCallWrapUpState          string `query:"get-call-wrap-up-state"`
	SaveCallWrapUp              string `query:"save-call-wrap-up"`
	PatchCallWrapUp             string `query:"patch-call-wrap-up"`
	DeleteCallTagLinks          string `query:"delete-call-tag-links"`
	InsertCallTagLink           string `query:"insert-call-tag-link"`
	CountActiveDispositionsIn   string `query:"count-active-dispositions-in"`
	CountActiveTagsIn           string `query:"count-active-tags-in"`
	SetCallWrapUpWebhook        string `query:"set-call-wrap-up-webhook"`
	ListCallTagsForCalls        string `query:"list-call-tags-for-calls"`

	// ---- call settlement (callcdr) ----
	MarkCallAnswered string `query:"mark-call-answered"`
	SettleCall       string `query:"settle-call"`

	// ---- orchestrator: IVR executor (ivr_executor.go) ----
	ResolveInboundNumber string `query:"resolve-inbound-number"`
	TenantOwnsNumber     string `query:"tenant-owns-number"`
	TenantOwnsTrunk      string `query:"tenant-owns-trunk"`
	TenantOwnsFlow       string `query:"tenant-owns-flow"`
	TenantOwnsAudioPath  string `query:"tenant-owns-audio-path"`
	InboundHeldElsewhere string `query:"inbound-number-held-elsewhere"`
	GetActiveFlowByID    string `query:"get-active-flow-by-id"`
	GetTeamMOH           string `query:"get-team-moh"`

	// ---- bootstrap / seed (first-boot + --seed-tenant CLI) ----
	CountTenants string `query:"count-tenants"`
	InsertTenant string `query:"insert-tenant"`
	InsertUser   string `query:"insert-user"`

	// ---- webhook notifier (shared: api + orchestrator) ----
	ListTenantWebhooks    string `query:"list-tenant-webhooks"`
	InsertWebhookDelivery string `query:"insert-webhook-delivery"`
	SetDeliveryPayload    string `query:"set-delivery-payload"`
	UpdateDeliveryAttempt string `query:"update-delivery-attempt"`
	MarkDeliverySuccess   string `query:"mark-delivery-success"`
	MarkDeliveryExhausted string `query:"mark-delivery-exhausted"`
}

// MustLoad parses the embedded queries.sql and returns a populated Queries.
// It panics on a malformed file or a struct tag with no matching block —
// both are deterministic, embedded-asset invariants (like template.Must), so
// failing loudly at construction surfaces a typo on the first boot/test.
func MustLoad() *Queries {
	q, err := Load()
	if err != nil {
		panic("queries: " + err.Error())
	}
	return q
}

// Load parses the embedded queries.sql into a Queries, returning an error if
// any tagged field has no matching `-- name:` block.
func Load() (*Queries, error) {
	m := parse(sqlFile)
	q := &Queries{}
	v := reflect.ValueOf(q).Elem()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("query")
		if tag == "" {
			continue
		}
		sql, ok := m[tag]
		if !ok {
			return nil, fmt.Errorf("queries.sql: missing -- name: %s", tag)
		}
		v.Field(i).SetString(sql)
	}
	return q, nil
}

// parse splits the goyesql-style named-query format into tag→SQL: a
// `-- name: <tag>` line starts a statement that runs until the next such line
// or EOF. Plain `--` comment lines are kept inside the body (pgx ignores
// them), so per-query explanations survive the move out of Go.
func parse(b []byte) map[string]string {
	out := map[string]string{}
	var name string
	var buf []string
	flush := func() {
		if name != "" {
			out[name] = strings.TrimSpace(strings.Join(buf, "\n"))
		}
		buf = nil
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "-- name:"); ok {
			flush()
			name = strings.TrimSpace(rest)
			continue
		}
		buf = append(buf, line)
	}
	flush()
	return out
}
