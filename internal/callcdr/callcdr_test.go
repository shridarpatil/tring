package callcdr_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pion/rtp"

	"github.com/shridarpatil/tring/internal/cache"
	"github.com/shridarpatil/tring/internal/callcdr"
	"github.com/shridarpatil/tring/internal/callrow"
	"github.com/shridarpatil/tring/internal/dbtest"
	"github.com/shridarpatil/tring/internal/ivr"
	"github.com/shridarpatil/tring/internal/logging"
	"github.com/shridarpatil/tring/internal/media/record"
)

// routingSink captures the last call.routing event's data, for asserting what the
// live dashboard would show as the ring target.
type routingSink struct {
	mu   sync.Mutex
	last map[string]any
}

func (s *routingSink) Publish(_ context.Context, _, typ string, data any) {
	if typ != "call.routing" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := data.(map[string]any); ok {
		s.last = m
	}
}

func (s *routingSink) lastTarget() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		return nil
	}
	return s.last["target"]
}

func opusPkt(ts uint32) *rtp.Packet {
	return &rtp.Packet{
		Header:  rtp.Header{Version: 2, PayloadType: 111, Timestamp: ts},
		Payload: []byte{0x78, 0x01, 0x02},
	}
}

// Campaign IVR answers update the CDR without recording. Both a later IVR
// transfer and an agent-assisted campaign must still record the human legs.
func TestCampaignRecordingStartsWithAgent(t *testing.T) {
	for _, mode := range []string{"ivr_transfer", "agent_assisted"} {
		t.Run(mode, func(t *testing.T) {
			fx := dbtest.Setup(t)
			ctx := context.Background()
			if _, err := fx.DB.Pool.Exec(ctx, `UPDATE tenants SET record_calls = true WHERE id = $1`, fx.TenantID); err != nil {
				t.Fatal(err)
			}
			var agentID uuid.UUID
			if err := fx.DB.Pool.QueryRow(ctx, `INSERT INTO users (tenant_id, sip_username) VALUES ($1, 'alice') RETURNING id`, fx.TenantID).Scan(&agentID); err != nil {
				t.Fatal(err)
			}
			l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil)
			roomID := fx.TenantID.String() + "/" + mode
			l.StartedOutbound(ctx, fx.TenantID, roomID, "16001122", "+919900112233", "", "")
			customer := l.Customer(roomID, "customer")
			rec, ok := customer.(*record.Recorder)
			if !ok {
				t.Fatal("expected customer recording sink")
			}
			t.Cleanup(func() { _ = rec.Close() })
			var carrierAnswer time.Time
			if mode == "ivr_transfer" {
				l.CarrierAnswered(roomID)
				var status string
				var gotAgent *uuid.UUID
				if err := fx.DB.Pool.QueryRow(ctx, `SELECT status::text, answered_at, agent_id FROM calls WHERE room_id = $1`, roomID).Scan(&status, &carrierAnswer, &gotAgent); err != nil {
					t.Fatal(err)
				}
				if status != "answered" || carrierAnswer.IsZero() || gotAgent != nil {
					t.Fatalf("carrier answer: status=%s at=%v agent=%v", status, carrierAnswer, gotAgent)
				}
			}
			for i := range 20 {
				if err := customer.WriteRTP("customer", opusPkt(uint32(i*960))); err != nil {
					t.Fatal(err)
				}
			}
			if tracks := rec.Tracks(); len(tracks) != 0 {
				t.Fatalf("recorded before agent connected: %+v", tracks)
			}
			agent := l.Answered(roomID, "agent", "alice")
			if agent == nil {
				t.Fatal("agent answer did not enable recording")
			}
			for i := range 20 {
				if err := customer.WriteRTP("customer", opusPkt(uint32((20+i)*960))); err != nil {
					t.Fatal(err)
				}
				if err := agent.WriteRTP("agent", opusPkt(uint32(i*960))); err != nil {
					t.Fatal(err)
				}
			}
			tracks := rec.Tracks()
			if len(tracks) != 2 {
				t.Fatalf("want both human legs: %+v", tracks)
			}
			for _, track := range tracks {
				if string(track.PID) != track.Role || (track.Role != "agent" && track.Role != "customer") {
					t.Fatalf("unexpected recording track: %+v", track)
				}
			}
			var gotAgent uuid.UUID
			var answeredAt time.Time
			if err := fx.DB.Pool.QueryRow(ctx, `SELECT agent_id, answered_at FROM calls WHERE room_id = $1`, roomID).Scan(&gotAgent, &answeredAt); err != nil {
				t.Fatal(err)
			}
			if gotAgent != agentID || (!carrierAnswer.IsZero() && !answeredAt.Equal(carrierAnswer)) {
				t.Fatalf("agent attribution or carrier answer changed: agent=%v at=%v", gotAgent, answeredAt)
			}
			l.Ended(roomID, "campaign_completed")
			deadline := time.Now().Add(5 * time.Second)
			for {
				var url string
				if err := fx.DB.Pool.QueryRow(ctx, `SELECT COALESCE(recording_url, '') FROM calls WHERE room_id = $1`, roomID).Scan(&url); err != nil {
					t.Fatal(err)
				}
				if url != "" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("human conversation recording was not finalized")
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

// TestLifecycleWritesCDRAndRecording covers the whole arc for a recorded call:
// Started (ringing row + recording_url) → media on both legs → Answered →
// Journey → Ended (settled row + finalized stereo file in the spool).
func TestLifecycleWritesCDRAndRecording(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	if _, err := fx.DB.Pool.Exec(ctx, `UPDATE tenants SET record_calls = true WHERE id = $1`, fx.TenantID); err != nil {
		t.Fatalf("enable recording: %v", err)
	}
	var agentID uuid.UUID
	if err := fx.DB.Pool.QueryRow(ctx,
		`INSERT INTO users (tenant_id, sip_username) VALUES ($1, 'alice') RETURNING id`,
		fx.TenantID).Scan(&agentID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	dir := t.TempDir()
	l := callcdr.New(fx.DB, nil, dir, nil, nil)

	roomID := fx.TenantID.String() + "/pstn-test"
	sink := l.Started(ctx, fx.TenantID, roomID, "+919900112233", "16001122", "phone", "", "caller-pid")
	if sink == nil {
		t.Fatal("expected a recording sink (tenant records)")
	}
	// Pre-answer caller audio (IVR/ringing) is DROPPED — capture starts at answer.
	for i := range 20 {
		_ = sink.WriteRTP("caller-pid", opusPkt(uint32(i*960)))
	}

	agentSink := l.Answered(roomID, "agent-pid", "alice") // arms the recorder
	if agentSink == nil {
		t.Fatal("expected the agent recording sink")
	}
	if l.Answered(roomID, "caller-pid", "alice") != nil {
		t.Fatal("the caller's own join must not mark answered")
	}
	// Post-answer: both legs speak — these are what land in the recording.
	for i := range 20 {
		_ = sink.WriteRTP("caller-pid", opusPkt(uint32((20+i)*960)))
		_ = agentSink.WriteRTP("agent-pid", opusPkt(uint32((20+i)*960)))
	}

	l.Journey(roomID, []ivr.Step{{NodeID: "g", NodeType: "greeting", Action: "play_audio", Outcome: "default"}})
	l.Ended(roomID, "caller_hangup")
	l.Ended(roomID, "again") // idempotent

	// Row settled? (recording_url is set asynchronously by finalize — checked
	// after the file appears, below.)
	var (
		legID, status, cause, source string
		duration                     int
		answeredOK                   bool
		journeyLen                   int
		gotAgent                     *uuid.UUID
	)
	err := fx.DB.Pool.QueryRow(ctx, `
		SELECT leg_id, status::text, hangup_cause,
		       COALESCE(duration_seconds, -1), answered_at IS NOT NULL,
		       jsonb_array_length(ivr_path), agent_id, source::text
		FROM calls WHERE tenant_id = $1`, fx.TenantID).
		Scan(&legID, &status, &cause, &duration, &answeredOK, &journeyLen, &gotAgent, &source)
	if err != nil {
		t.Fatalf("read call row: %v", err)
	}
	if status != "ended" || cause != "caller_hangup" || !answeredOK || duration < 0 {
		t.Fatalf("row = status %s cause %s answered %v dur %d", status, cause, answeredOK, duration)
	}
	if source != "phone" {
		t.Fatalf("source = %s, want phone", source)
	}
	if journeyLen != 1 {
		t.Fatalf("journey %d", journeyLen)
	}
	if gotAgent == nil || *gotAgent != agentID {
		t.Fatalf("agent_id = %v, want %v (answering agent not attributed)", gotAgent, agentID)
	}

	// Recording finalized (async) → <dir>/<legID>.ogg with the OggS magic.
	final := filepath.Join(dir, legID+".ogg")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(final); err == nil && len(b) > 4 && string(b[:4]) == "OggS" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("finalized recording %s never appeared", final)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// recording_url is published ONLY once the file exists (so a no-media call
	// never advertises a dead recording). Poll briefly — set just after the file.
	deadline = time.Now().Add(2 * time.Second)
	for {
		var recURL string
		if err := fx.DB.Pool.QueryRow(ctx,
			`SELECT COALESCE(recording_url,'') FROM calls WHERE leg_id = $1`, legID).Scan(&recURL); err != nil {
			t.Fatalf("read recording_url: %v", err)
		} else if recURL != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recording_url never set after the file was finalized")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestNoMediaLeavesNoRecordingURL is the regression for the "recording not
// available yet" bug: a recorded call that captures NO audio (silent caller /
// IVR-only / no-answer) must NOT advertise a recording_url, so the UI shows no
// dead play button.
func TestNoMediaLeavesNoRecordingURL(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	if _, err := fx.DB.Pool.Exec(ctx, `UPDATE tenants SET record_calls = true WHERE id = $1`, fx.TenantID); err != nil {
		t.Fatalf("enable recording: %v", err)
	}
	dir := t.TempDir()
	l := callcdr.New(fx.DB, nil, dir, nil, nil)

	roomID := fx.TenantID.String() + "/silent"
	if sink := l.Started(ctx, fx.TenantID, roomID, "+9199", "16001122", "phone", "", "caller-pid"); sink == nil {
		t.Fatal("expected a recording sink (tenant records)")
	}
	// No WriteRTP — the caller never spoke. End the call.
	l.Ended(roomID, "no_answer")

	// Give the async finalize time to run, then assert NO url and NO file.
	time.Sleep(500 * time.Millisecond)
	var recURL string
	if err := fx.DB.Pool.QueryRow(ctx,
		`SELECT COALESCE(recording_url,'') FROM calls WHERE tenant_id = $1`, fx.TenantID).Scan(&recURL); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if recURL != "" {
		t.Fatalf("no media captured but recording_url = %q (dead play button)", recURL)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("no media but spool has files: %v", entries)
	}
}

// TestStartedOutboundRecordsOutboundDirection is the regression guard for the
// agent-initiated-outbound mislabeling bug: StartedOutbound (unlike Started,
// which always writes 'inbound') must land a `calls` row with
// direction='outbound' and source='phone', and the live-dashboard ringingEvent
// it publishes must say "outbound" too — not the "inbound"/"phone" tuple every
// call used to get regardless of who initiated it. It also guards the
// supervisor-routing regression (Task 4d): the row's room_id must be
// persisted — get-supervise-target reads room_id, so a NULL here silently
// made agent-initiated outbound calls unsupervisable.
func TestStartedOutboundRecordsOutboundDirection(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	if _, err := fx.DB.Pool.Exec(ctx, `UPDATE tenants SET record_calls = false WHERE id = $1`, fx.TenantID); err != nil {
		t.Fatalf("disable recording: %v", err)
	}
	dir := t.TempDir()
	l := callcdr.New(fx.DB, nil, dir, nil, nil)

	roomID := fx.TenantID.String() + "/agent-dial"
	sink := l.StartedOutbound(ctx, fx.TenantID, roomID, "16001122", "+919900112233", "", "caller-pid")
	if sink != nil {
		t.Fatal("tenant has record_calls off — no sink expected")
	}
	l.Ended(roomID, "caller_hangup")

	var direction, source, gotRoomID string
	err := fx.DB.Pool.QueryRow(ctx,
		`SELECT direction::text, source::text, COALESCE(room_id, '') FROM calls WHERE tenant_id = $1`, fx.TenantID).
		Scan(&direction, &source, &gotRoomID)
	if err != nil {
		t.Fatalf("read call row: %v", err)
	}
	if direction != "outbound" {
		t.Fatalf("direction = %q, want outbound", direction)
	}
	if source != "phone" {
		t.Fatalf("source = %q, want phone", source)
	}
	if gotRoomID != roomID {
		t.Fatalf("room_id = %q, want %q (supervisor routing needs this persisted)", gotRoomID, roomID)
	}
}

// TestTimelineEvents covers the durable per-call history (call_events): the full
// routing arc — started → ring → no_answer → ring → answered → transfer → ended —
// lands as ordered, typed rows with resolved detail (team name, agent name).
func TestTimelineEvents(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	if _, err := fx.DB.Pool.Exec(ctx,
		`INSERT INTO users (tenant_id, sip_username, display_name) VALUES ($1,'alice','Alice A')`,
		fx.TenantID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil)
	roomID := fx.TenantID.String() + "/tl-test"

	l.Started(ctx, fx.TenantID, roomID, "+15551230000", "Support flow", "web", "", "caller-pid")
	l.RingStart(ctx, roomID, "Sales", "")    // team window opens (live label only)
	l.RingAgent(roomID, "alice")             // Alice is actually rung → ring(Alice A)
	l.RingStop(roomID)                       // window ends unanswered → no_answer([Alice A])
	l.RingStart(ctx, roomID, "", "alice")    // direct-agent window
	l.RingAgent(roomID, "alice")             // ring(Alice A)
	l.Answered(roomID, "agent-pid", "alice") // answered by Alice
	l.Transferred(roomID, "alice", "Bob")    // agent blind-transfers onward
	l.Ended(roomID, "caller_hangup")

	// agent := detail->>'agent' (ring/answered); noAns := first name in detail->'agents'
	// (no_answer); to := detail->>'to' (transfer).
	rows, err := fx.DB.Pool.Query(ctx,
		`SELECT type, COALESCE(detail->>'agent',''), COALESCE(detail->'agents'->>0,''), COALESCE(detail->>'to','')
		 FROM call_events WHERE tenant_id = $1 ORDER BY seq ASC`, fx.TenantID)
	if err != nil {
		t.Fatalf("read call_events: %v", err)
	}
	defer rows.Close()
	var types, agents, noAns, tos []string
	for rows.Next() {
		var typ, agent, na, to string
		if err := rows.Scan(&typ, &agent, &na, &to); err != nil {
			t.Fatalf("scan: %v", err)
		}
		types = append(types, typ)
		agents = append(agents, agent)
		noAns = append(noAns, na)
		tos = append(tos, to)
	}
	want := []string{"started", "ring", "no_answer", "ring", "answered", "transfer", "ended"}
	if len(types) != len(want) {
		t.Fatalf("timeline = %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("event %d = %q, want %q (full: %v)", i, types[i], want[i], types)
		}
	}
	// ring events name the agent, not the team.
	if agents[1] != "Alice A" || agents[3] != "Alice A" {
		t.Fatalf("ring agent = %q/%q, want resolved display name Alice A", agents[1], agents[3])
	}
	if noAns[2] != "Alice A" {
		t.Fatalf("no_answer agents[0] = %q, want Alice A", noAns[2])
	}
	if agents[4] != "Alice A" {
		t.Fatalf("answered agent = %q, want Alice A", agents[4])
	}
	if tos[5] != "Bob" {
		t.Fatalf("transfer to = %q, want Bob", tos[5])
	}
}

// TestRingAgentLiveShowsAgentName is the regression for "live calls show the team
// name": once an agent is actually rung, the live dashboard ring target must be
// that agent's display name, overriding the team label RingStart set.
func TestRingAgentLiveShowsAgentName(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	if _, err := fx.DB.Pool.Exec(ctx,
		`INSERT INTO users (tenant_id, sip_username, display_name) VALUES ($1,'alice','Alice A')`,
		fx.TenantID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	sink := &routingSink{}
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, sink)
	roomID := fx.TenantID.String() + "/live-test"

	l.Started(ctx, fx.TenantID, roomID, "visitor", "Support flow", "web", "", "caller-pid")
	l.RingStart(ctx, roomID, "Sales", "") // team label published first
	if got := sink.lastTarget(); got != "Sales" {
		t.Fatalf("pre-ring live target = %v, want the team label Sales", got)
	}
	l.RingAgent(roomID, "alice") // now an agent is actually ringing
	if got := sink.lastTarget(); got != "Alice A" {
		t.Fatalf("live ring target = %v, want the agent name Alice A (not the team)", got)
	}
}

// A ring_all popup is recorded (RingAgent) after it's sent, so an agent can
// answer before another rung agent's live "ringing" event goes out. That late
// event must not flip the answered call back to "ringing → <agent>" — prod
// 2026-11-04. A transfer opens a new window (RingStart), which rings again.
func TestLateRingAgentAfterAnswerKeepsTalking(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	if _, err := fx.DB.Pool.Exec(ctx,
		`INSERT INTO users (tenant_id, sip_username, display_name) VALUES ($1,'alice','Alice A'), ($1,'bob','Bob B')`,
		fx.TenantID); err != nil {
		t.Fatalf("seed agents: %v", err)
	}
	sink := &routingSink{}
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, sink)
	roomID := fx.TenantID.String() + "/late-ring"

	l.Started(ctx, fx.TenantID, roomID, "visitor", "Support flow", "web", "", "caller-pid")
	l.RingStart(ctx, roomID, "Sales", "")
	l.RingAgent(roomID, "alice")
	l.Answered(roomID, "alice-pid", "alice")
	l.RingAgent(roomID, "bob") // bob's ring row lands after alice answered
	if got, _ := sink.lastTarget().(string); strings.Contains(got, "Bob B") {
		t.Fatalf("late ring event after the answer re-published ringing → %q", got)
	}

	l.RingStart(ctx, roomID, "", "bob") // alice transfers to bob: a new ring window
	l.RingAgent(roomID, "bob")
	if got := sink.lastTarget(); got != "Bob B" {
		t.Fatalf("transfer ring target = %v, want Bob B", got)
	}
}

// TestNoRecordingWhenTenantOff: CDR still written, but no sink and no file.
// (record_calls defaults to true in the schema, so disable it explicitly.)
func TestNoRecordingWhenTenantOff(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	if _, err := fx.DB.Pool.Exec(ctx, `UPDATE tenants SET record_calls = false WHERE id = $1`, fx.TenantID); err != nil {
		t.Fatalf("disable recording: %v", err)
	}
	dir := t.TempDir()
	l := callcdr.New(fx.DB, nil, dir, nil, nil)

	roomID := fx.TenantID.String() + "/web-x"
	if sink := l.Started(ctx, fx.TenantID, roomID, "visitor", "Support", "web", "cust_42", "p1"); sink != nil {
		t.Fatal("tenant has record_calls off — no sink expected")
	}
	l.Ended(roomID, "ended")

	var status, ref string
	err := fx.DB.Pool.QueryRow(ctx,
		`SELECT status::text, COALESCE(client_ref,'') FROM calls WHERE tenant_id = $1`, fx.TenantID).
		Scan(&status, &ref)
	if err != nil {
		t.Fatalf("read row: %v", err)
	}
	if status != "ended" || ref != "cust_42" {
		t.Fatalf("status %s ref %q", status, ref)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("unexpected files in spool: %v", entries)
	}
}

// TestLogLinesCarryCallID: while a call is live, any log line naming its room
// (from signaling, the IVR, the SFU, …) gets call=<id>; once it ends, not.
func TestLogLinesCarryCallID(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	if _, err := fx.DB.Pool.Exec(ctx, `UPDATE tenants SET record_calls = false WHERE id = $1`, fx.TenantID); err != nil {
		t.Fatalf("disable recording: %v", err)
	}
	var buf bytes.Buffer
	log := slog.New(logging.WithCallIDs(slog.NewTextHandler(&buf, nil)))
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil)

	roomID := fx.TenantID.String() + "/pstn-logs"
	l.Started(ctx, fx.TenantID, roomID, "+919800000001", "+919800000002", "phone", "", "caller-pid")
	callID := l.CallID(roomID)
	log.Info("ivr started", "room", roomID)
	l.Ended(roomID, "caller_hangup")
	log.Info("pstn: room ended", "room", roomID)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if want := "call=" + callID.String(); !strings.Contains(lines[0], want) {
		t.Errorf("live call line %q lacks %s", lines[0], want)
	}
	if strings.Contains(lines[1], "call=") {
		t.Errorf("line after the call ended still tagged: %q", lines[1])
	}
}

// TestConnectCallRecordsBothLegs: a two-number connect opens its row before
// the client leg exists (Customer names it later) and records agent + client
// like any answered call.
func TestConnectCallRecordsBothLegs(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	if _, err := fx.DB.Pool.Exec(ctx, `UPDATE tenants SET record_calls = true WHERE id = $1`, fx.TenantID); err != nil {
		t.Fatalf("enable recording: %v", err)
	}
	dir := t.TempDir()
	l := callcdr.New(fx.DB, nil, dir, nil, nil)
	roomID := fx.TenantID.String() + "/connect-test"
	l.StartedOutbound(ctx, fx.TenantID, roomID, "+919876543210", "+919812345678", "", "")
	if l.CallID(roomID) == uuid.Nil {
		t.Fatal("no call row opened")
	}

	clientSink := l.Customer(roomID, "out-client")
	agentSink := l.Answered(roomID, "out-agent", "")
	if clientSink == nil || agentSink == nil {
		t.Fatalf("sinks: client %v agent %v, want both (tenant records)", clientSink, agentSink)
	}
	for i := range 20 {
		_ = clientSink.WriteRTP("out-client", opusPkt(uint32(i*960)))
		_ = agentSink.WriteRTP("out-agent", opusPkt(uint32(i*960)))
	}
	l.Ended(roomID, "client_hangup")

	var legID, status, cause, direction string
	if err := fx.DB.Pool.QueryRow(ctx, `SELECT leg_id, status::text, hangup_cause, direction::text FROM calls WHERE tenant_id = $1`,
		fx.TenantID).Scan(&legID, &status, &cause, &direction); err != nil {
		t.Fatalf("read call row: %v", err)
	}
	if status != "ended" || cause != "client_hangup" || direction != "outbound" {
		t.Fatalf("row = %s/%s/%s, want ended/client_hangup/outbound", status, cause, direction)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var recURL string
		_ = fx.DB.Pool.QueryRow(ctx, `SELECT COALESCE(recording_url,'') FROM calls WHERE leg_id = $1`, legID).Scan(&recURL)
		if recURL != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("recording never finalized")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestFailedSettlesFailed: a call that never connected settles as failed with
// its cause, not ended.
func TestFailedSettlesFailed(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil)
	roomID := fx.TenantID.String() + "/connect-fail"
	l.StartedOutbound(ctx, fx.TenantID, roomID, "+919876543210", "+919812345678", "", "")
	l.Failed(roomID, "agent_not_answered")
	l.Ended(roomID, "late") // first settlement wins

	var status, cause string
	if err := fx.DB.Pool.QueryRow(ctx, `SELECT status::text, hangup_cause FROM calls WHERE tenant_id = $1`, fx.TenantID).
		Scan(&status, &cause); err != nil {
		t.Fatalf("read call row: %v", err)
	}
	if status != "failed" || cause != "agent_not_answered" {
		t.Errorf("row = %s/%s, want failed/agent_not_answered", status, cause)
	}
}

// The tenant's recording settings are served from the cache once read, and
// re-read from the DB after the api drops the key on a settings change.
func TestRecordingSettingsThroughCache(t *testing.T) {
	fx := dbtest.Setup(t)
	addr := os.Getenv("TRING_TEST_REDIS")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	c, err := cache.New(addr, os.Getenv("TRING_TEST_REDIS_PASSWORD"))
	if err != nil || c == nil {
		t.Skipf("redis not reachable at %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	key := callrow.RecordingCacheKey(fx.TenantID)
	_ = c.Delete(ctx, key)
	setRecording := func(on bool) {
		t.Helper()
		if _, err := fx.DB.Pool.Exec(ctx, `UPDATE tenants SET record_calls = $2 WHERE id = $1`, fx.TenantID, on); err != nil {
			t.Fatalf("set record_calls: %v", err)
		}
	}
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil).WithCache(c)
	start := func(n int) bool {
		roomID := fmt.Sprintf("%s/cache-%d", fx.TenantID, n)
		defer l.Ended(roomID, "test")
		return l.Started(ctx, fx.TenantID, roomID, "+919900112233", "16001122", "phone", "", "caller-pid") != nil
	}

	setRecording(true)
	if !start(1) {
		t.Fatal("cold read: expected a recording sink")
	}
	setRecording(false) // behind the cache's back
	if !start(2) {
		t.Error("warm read: expected the cached setting (recording on)")
	}
	_ = c.Delete(ctx, key) // what the api does on PATCH /v1/tenants/me
	if start(3) {
		t.Error("after invalidate: expected recording off")
	}
}

// An agent's id + label are cached once looked up: a ring after the row
// changes still names the agent as first read.
func TestAgentLookupThroughCache(t *testing.T) {
	fx := dbtest.Setup(t)
	addr := os.Getenv("TRING_TEST_REDIS")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	c, err := cache.New(addr, os.Getenv("TRING_TEST_REDIS_PASSWORD"))
	if err != nil || c == nil {
		t.Skipf("redis not reachable at %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	if _, err := fx.DB.Pool.Exec(ctx, `UPDATE tenants SET record_calls = false WHERE id = $1`, fx.TenantID); err != nil {
		t.Fatalf("disable recording: %v", err)
	}
	if _, err := fx.DB.Pool.Exec(ctx,
		`INSERT INTO users (tenant_id, sip_username, display_name) VALUES ($1,'carol','Carol A')`,
		fx.TenantID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	_ = c.Delete(ctx, "agent:sip:"+fx.TenantID.String()+":carol")
	_ = c.Delete(ctx, callrow.RecordingCacheKey(fx.TenantID))
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil).WithCache(c)

	ringName := func(n int) string {
		t.Helper()
		roomID := fmt.Sprintf("%s/agent-cache-%d", fx.TenantID, n)
		l.Started(ctx, fx.TenantID, roomID, "+919900112233", "16001122", "phone", "", "caller-pid")
		l.RingAgent(roomID, "carol")
		callID := l.CallID(roomID)
		l.Ended(roomID, "test")
		var name string
		if err := fx.DB.Pool.QueryRow(ctx,
			`SELECT detail->>'agent' FROM call_events WHERE call_id = $1 AND type = 'ring'`, callID).Scan(&name); err != nil {
			t.Fatalf("read ring event: %v", err)
		}
		return name
	}

	if got := ringName(1); got != "Carol A" {
		t.Fatalf("cold ring named %q, want Carol A", got)
	}
	if _, err := fx.DB.Pool.Exec(ctx, `UPDATE users SET display_name = 'Carol B' WHERE sip_username = 'carol'`); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if got := ringName(2); got != "Carol A" {
		t.Errorf("warm ring named %q, want cached Carol A", got)
	}
}

// RecheckAgentID reads the database past a stale cache entry and corrects
// it: refilled for a renamed user's SIP username now naming someone else,
// dropped once the user is gone, so the cached AgentID agrees from then on.
func TestRecheckAgentIDCorrectsCache(t *testing.T) {
	fx := dbtest.Setup(t)
	addr := os.Getenv("TRING_TEST_REDIS")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	c, err := cache.New(addr, os.Getenv("TRING_TEST_REDIS_PASSWORD"))
	if err != nil || c == nil {
		t.Skipf("redis not reachable at %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	key := callcdr.AgentCacheKey(fx.TenantID, "dave")
	_ = c.Delete(ctx, key)
	var first uuid.UUID
	if err := fx.DB.Pool.QueryRow(ctx,
		`INSERT INTO users (tenant_id, sip_username, display_name) VALUES ($1,'dave','Dave') RETURNING id`,
		fx.TenantID).Scan(&first); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	a := callcdr.NewAgents(fx.DB, c)
	if id, err := a.AgentID(ctx, fx.TenantID, "dave"); err != nil || id != first {
		t.Fatalf("warm lookup = %v, %v; want %v", id, err, first)
	}

	// The SIP username moves to another user behind the cache's back.
	if _, err := fx.DB.Pool.Exec(ctx, `UPDATE users SET sip_username = 'dave-old' WHERE id = $1`, first); err != nil {
		t.Fatalf("rename: %v", err)
	}
	var second uuid.UUID
	if err := fx.DB.Pool.QueryRow(ctx,
		`INSERT INTO users (tenant_id, sip_username) VALUES ($1,'dave') RETURNING id`, fx.TenantID).Scan(&second); err != nil {
		t.Fatalf("seed second agent: %v", err)
	}
	if id, _ := a.AgentID(ctx, fx.TenantID, "dave"); id != first {
		t.Fatalf("cached lookup = %v, want the stale %v", id, first)
	}
	if id, err := a.RecheckAgentID(ctx, fx.TenantID, "dave"); err != nil || id != second {
		t.Fatalf("recheck = %v, %v; want %v", id, err, second)
	}
	if id, _ := a.AgentID(ctx, fx.TenantID, "dave"); id != second {
		t.Fatalf("cached lookup after the recheck = %v, want %v", id, second)
	}

	// The user is deleted behind the cache's back.
	if _, err := fx.DB.Pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, second); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if id, err := a.RecheckAgentID(ctx, fx.TenantID, "dave"); err != nil || id != uuid.Nil {
		t.Fatalf("recheck = %v, %v; want no user", id, err)
	}
	if _, ok := c.Get(ctx, key); ok {
		t.Fatal("cache entry left after the recheck found no user")
	}
	if id, err := a.AgentID(ctx, fx.TenantID, "dave"); err != nil || id != uuid.Nil {
		t.Fatalf("lookup after the recheck = %v, %v; want no user", id, err)
	}
}

// TestRingStartStampsCallTeam: a team ring window attributes the call to that
// team (calls.team), even with the events sink off, and the last team wins.
// The write is asynchronous, so the test polls for it.
func TestRingStartStampsCallTeam(t *testing.T) {
	fx := dbtest.Setup(t)
	ctx := context.Background()
	l := callcdr.New(fx.DB, nil, t.TempDir(), nil, nil) // nil events sink
	roomID := fx.TenantID.String() + "/team-stamp"
	l.Started(ctx, fx.TenantID, roomID, "+15551230000", "Support flow", "web", "", "caller-pid")

	team := func() string {
		t.Helper()
		var got *string
		if err := fx.DB.Pool.QueryRow(ctx, `SELECT team FROM calls WHERE tenant_id = $1`, fx.TenantID).Scan(&got); err != nil {
			t.Fatalf("read team: %v", err)
		}
		if got == nil {
			return "<nil>"
		}
		return *got
	}
	waitTeam := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		got := team()
		for got != want && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			got = team()
		}
		if got != want {
			t.Fatalf("team = %q, want %q", got, want)
		}
	}

	l.RingStart(ctx, roomID, "", "alice") // direct-agent ring: no team, no write
	if got := team(); got != "<nil>" {
		t.Fatalf("team after agent ring = %q, want NULL", got)
	}
	l.RingStart(ctx, roomID, "sales", "")
	waitTeam("sales")
	// Back-to-back transfers: the latest team must land last.
	l.RingStart(ctx, roomID, "billing", "")
	l.RingStart(ctx, roomID, "support", "")
	waitTeam("support")
	l.Ended(roomID, "caller_hangup")
}
