package fsplug

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/shridarpatil/tring/internal/media/room"
)

func TestPlugInboundAnswerAndBye(t *testing.T) {
	cfg := Config{SIPListen: "127.0.0.1:15060", SIPAdvertise: "127.0.0.1", RTPMin: 12200, RTPMax: 12300, OpusPT: 111, DTMFPT: 101}
	p, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)

	inbound := make(chan room.InboundCall, 1)
	p.OnInbound(func(ic room.InboundCall) { inbound <- ic })

	// --- fake FreeSWITCH: a sipgo client that INVITEs the plug ---
	ua, _ := sipgo.NewUA()
	client, _ := sipgo.NewClient(ua)
	contact := sip.ContactHeader{Address: sip.Uri{User: "fs", Host: "127.0.0.1", Port: 15061}}
	dc := sipgo.NewDialogClientCache(client, contact)

	offer := []byte(fsOffer) // from sdp_test.go
	recipient := sip.Uri{User: "919000000001", Host: "127.0.0.1", Port: 15060}
	dlg, err := dc.Invite(ctx, recipient, offer, sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}

	var ic room.InboundCall
	select {
	case ic = <-inbound:
	case <-time.After(2 * time.Second):
		t.Fatal("OnInbound never fired")
	}
	if ic.To != "919000000001" {
		t.Fatalf("To = %q, want the dialed DID", ic.To)
	}

	leg, err := p.Answer(ic.CallID)
	if err != nil {
		t.Fatal(err)
	}
	if err := dlg.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := dlg.Ack(ctx); err != nil {
		t.Fatal(err)
	}

	// Client BYE → Leg.Done must fire.
	go dlg.Bye(ctx)
	select {
	case <-leg.Done:
	case <-time.After(2 * time.Second):
		t.Fatal("Leg.Done never fired on BYE")
	}
	_ = leg.Source.Close()
}

func TestPlugHangupUnansweredNoPanic(t *testing.T) {
	cfg := Config{SIPListen: "127.0.0.1:15080", SIPAdvertise: "127.0.0.1", RTPMin: 12600, RTPMax: 12700, OpusPT: 111, DTMFPT: 101}
	p, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)

	inbound := make(chan room.InboundCall, 1)
	p.OnInbound(func(ic room.InboundCall) { inbound <- ic })

	// --- fake FreeSWITCH: a sipgo client that INVITEs the plug ---
	ua, _ := sipgo.NewUA()
	client, _ := sipgo.NewClient(ua)
	contact := sip.ContactHeader{Address: sip.Uri{User: "fs", Host: "127.0.0.1", Port: 15081}}
	dc := sipgo.NewDialogClientCache(client, contact)

	offer := []byte(fsOffer) // from sdp_test.go
	recipient := sip.Uri{User: "919000000002", Host: "127.0.0.1", Port: 15080}
	_, err = dc.Invite(ctx, recipient, offer, sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}

	var ic room.InboundCall
	select {
	case ic = <-inbound:
	case <-time.After(2 * time.Second):
		t.Fatal("OnInbound never fired")
	}

	// Hangup WITHOUT ever calling Answer must not panic and must return nil.
	if err := p.Hangup(ic.CallID); err != nil {
		t.Fatalf("Hangup on unanswered call returned error: %v", err)
	}

	// The client's INVITE will simply time out later (ringTimeout on the
	// plug side) since we never responded; nothing further to assert.
}

func TestPlugRejectUnknownDID(t *testing.T) {
	cfg := Config{SIPListen: "127.0.0.1:15070", SIPAdvertise: "127.0.0.1", RTPMin: 12400, RTPMax: 12500, OpusPT: 111, DTMFPT: 101}
	p, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	p.OnInbound(func(ic room.InboundCall) { _ = p.Reject(ic.CallID) })

	ua, _ := sipgo.NewUA()
	client, _ := sipgo.NewClient(ua)
	contact := sip.ContactHeader{Address: sip.Uri{User: "fs", Host: "127.0.0.1", Port: 15071}}
	dc := sipgo.NewDialogClientCache(client, contact)
	dlg, err := dc.Invite(ctx, sip.Uri{User: "999", Host: "127.0.0.1", Port: 15070}, []byte(fsOffer), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	err = dlg.WaitAnswer(ctx, sipgo.AnswerOptions{})
	if err == nil {
		t.Fatal("expected a non-2xx (reject), got an answer")
	}
}

// TestPlugAnswersOfferedCodec: the plug answers the codec FreeSWITCH offers —
// a carrier call's G.711 law (relayed, no transcode) or a WhatsApp call's Opus
// (full band) — and its leg reports it, which sets the room's codec.
func TestPlugAnswersOfferedCodec(t *testing.T) {
	cfg := Config{SIPListen: "127.0.0.1:15070", SIPAdvertise: "127.0.0.1", RTPMin: 12400, RTPMax: 12500, OpusPT: 111, DTMFPT: 101}
	p, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	inbound := make(chan room.InboundCall, 1)
	p.OnInbound(func(ic room.InboundCall) { inbound <- ic })

	ua, _ := sipgo.NewUA()
	client, _ := sipgo.NewClient(ua)
	dc := sipgo.NewDialogClientCache(client, sip.ContactHeader{Address: sip.Uri{User: "fs", Host: "127.0.0.1", Port: 15071}})

	pcmaOffer := strings.NewReplacer("RTP/AVP 111 101", "RTP/AVP 8 101", "a=rtpmap:111 opus/48000/2", "a=rtpmap:8 PCMA/8000",
		"telephone-event/48000", "telephone-event/8000").Replace(fsOffer)
	for _, tc := range []struct {
		offer string
		codec room.Codec
		want  string // in the answer
	}{
		{pcmaOffer, room.PCMA, "m=audio 12400 RTP/AVP 8 101"},
		{fsOffer, room.Opus, "opus/48000/2"},
	} {
		dlg, err := dc.Invite(ctx, sip.Uri{User: "919000000001", Host: "127.0.0.1", Port: 15070}, []byte(tc.offer),
			sip.NewHeader("Content-Type", "application/sdp"))
		if err != nil {
			t.Fatal(err)
		}
		var ic room.InboundCall
		select {
		case ic = <-inbound:
		case <-time.After(2 * time.Second):
			t.Fatal("OnInbound never fired")
		}
		leg, err := p.Answer(ic.CallID)
		if err != nil {
			t.Fatal(err)
		}
		if leg.Codec != tc.codec {
			t.Errorf("leg codec = %q, want %q", leg.Codec, tc.codec)
		}
		if err := dlg.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
			t.Fatal(err)
		}
		ans := string(dlg.InviteResponse.Body())
		if !strings.Contains(ans, tc.want) {
			t.Errorf("%s offer: answer lacks %q:\n%s", tc.codec, tc.want, ans)
		}
		if strings.Contains(ans, "maxplaybackrate") {
			t.Errorf("%s offer: answer caps Opus (WhatsApp is full band):\n%s", tc.codec, ans)
		}
		_ = dlg.Ack(ctx)
		_ = dlg.Bye(ctx)
		<-leg.Done
	}
}

// inviteStatus INVITEs a plug listening on 127.0.0.1:port and returns the
// final response's status code (200 if it answered).
func inviteStatus(t *testing.T, ctx context.Context, port, fromPort int) int {
	t.Helper()
	ua, _ := sipgo.NewUA()
	client, _ := sipgo.NewClient(ua)
	contact := sip.ContactHeader{Address: sip.Uri{User: "fs", Host: "127.0.0.1", Port: fromPort}}
	dc := sipgo.NewDialogClientCache(client, contact)
	dlg, err := dc.Invite(ctx, sip.Uri{User: "919000000001", Host: "127.0.0.1", Port: port}, []byte(fsOffer), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	err = dlg.WaitAnswer(ctx, sipgo.AnswerOptions{})
	var de *sipgo.ErrDialogResponse
	if errors.As(err, &de) {
		return de.Res.StatusCode
	}
	if err != nil {
		t.Fatal(err)
	}
	return 200
}

// TestPlugAllowedSources: the plug takes SIP from this host (where FreeSWITCH
// runs) and from AllowFrom, and nothing else.
func TestPlugAllowedSources(t *testing.T) {
	cfg := Config{SIPListen: "127.0.0.1:15590", SIPAdvertise: "127.0.0.1", RTPMin: 13200, RTPMax: 13300,
		AllowFrom: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}}
	p, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	for src, want := range map[string]bool{
		"127.0.0.1:5080":          true,  // FreeSWITCH on this host
		"198.51.100.7:5080":       true,  // AllowFrom
		"203.0.113.9:5080":        false, // the internet
		"[::ffff:127.0.0.1]:5080": true,
		"not-an-addr":             false,
	} {
		if got := p.allowed(src); got != want {
			t.Errorf("allowed(%q) = %v, want %v", src, got, want)
		}
	}
}

// TestPlugRejectsDisallowedSource: an INVITE from outside the allow-list gets
// 403 and never reaches the signaling layer as an inbound call.
func TestPlugRejectsDisallowedSource(t *testing.T) {
	cfg := Config{SIPListen: "127.0.0.1:15690", SIPAdvertise: "127.0.0.1", RTPMin: 13400, RTPMax: 13500, OpusPT: 111, DTMFPT: 101}
	p, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	p.allow = []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")} // loopback no longer allowed
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go p.Run(ctx)
	p.OnInbound(func(room.InboundCall) { t.Error("OnInbound fired for a disallowed source") })

	if got := inviteStatus(t, ctx, 15690, 15691); got != sip.StatusForbidden {
		t.Fatalf("status = %d, want 403", got)
	}
}

// TestPlugRejectsAtCapacity: once live calls fill the RTP port range, a new
// INVITE gets 503 instead of parking a goroutine for the ring timeout.
func TestPlugRejectsAtCapacity(t *testing.T) {
	cfg := Config{SIPListen: "127.0.0.1:15790", SIPAdvertise: "127.0.0.1", RTPMin: 13600, RTPMax: 13600, OpusPT: 111, DTMFPT: 101}
	p, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	p.calls["existing"] = &call{responded: make(chan struct{})} // the one port's call
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go p.Run(ctx)
	p.OnInbound(func(room.InboundCall) { t.Error("OnInbound fired past capacity") })

	if got := inviteStatus(t, ctx, 15790, 15791); got != sip.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", got)
	}
}

// A caller who hangs up while the DID is still resolving makes FreeSWITCH
// CANCEL the INVITE before Answer runs. Answer's 200 then fails, and the call
// must still release its slot — leaked entries count against maxCalls until
// every new INVITE is refused 503 Busy.
func TestPlugAnswerAfterCancelFreesSlot(t *testing.T) {
	cfg := Config{SIPListen: "127.0.0.1:15890", SIPAdvertise: "127.0.0.1", RTPMin: 13800, RTPMax: 13900, OpusPT: 111, DTMFPT: 101}
	p, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go p.Run(ctx)

	inbound := make(chan room.InboundCall, 1)
	p.OnInbound(func(ic room.InboundCall) { inbound <- ic })

	ua, _ := sipgo.NewUA()
	client, _ := sipgo.NewClient(ua)
	contact := sip.ContactHeader{Address: sip.Uri{User: "fs", Host: "127.0.0.1", Port: 15891}}
	dc := sipgo.NewDialogClientCache(client, contact)
	dlg, err := dc.Invite(ctx, sip.Uri{User: "919000000003", Host: "127.0.0.1", Port: 15890}, []byte(fsOffer), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	var ic room.InboundCall
	select {
	case ic = <-inbound:
	case <-time.After(2 * time.Second):
		t.Fatal("OnInbound never fired")
	}

	// Cancelling WaitAnswer's ctx makes sipgo send CANCEL for the INVITE.
	waitCtx, waitCancel := context.WithCancel(ctx)
	waitCancel()
	_ = dlg.WaitAnswer(waitCtx, sipgo.AnswerOptions{})

	time.Sleep(200 * time.Millisecond) // let the CANCEL reach the plug (test-only)

	if _, err := p.Answer(ic.CallID); err == nil {
		t.Fatal("Answer after CANCEL succeeded; want the failed 200 to surface")
	}
	if c := p.get(ic.CallID); c != nil {
		t.Fatal("call still registered after Answer failed; it leaks a capacity slot")
	}
}

// fakeFS is a sipgo UA standing in for FreeSWITCH: it INVITEs the plug and
// listens on fsPort so in-dialog requests the plug sends (BYE) get answered.
func fakeFS(t *testing.T, ctx context.Context, fsPort int) *sipgo.DialogClientCache {
	t.Helper()
	ua, _ := sipgo.NewUA()
	client, _ := sipgo.NewClient(ua)
	srv, _ := sipgo.NewServer(ua)
	dc := sipgo.NewDialogClientCache(client, sip.ContactHeader{Address: sip.Uri{User: "fs", Host: "127.0.0.1", Port: fsPort}})
	srv.OnBye(func(req *sip.Request, tx sip.ServerTransaction) { _ = dc.ReadBye(req, tx) })
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: fsPort})
	if err != nil {
		t.Fatal(err)
	}
	go func() { <-ctx.Done(); _ = conn.Close() }()
	go func() { _ = srv.ServeUDP(conn) }()
	return dc
}

// Every inbound dialog Tring ends itself must leave sipgo's dialog cache:
// only a remote BYE (ReadBye) closes the session on its own, so without an
// explicit Close each Reject / Hangup leaks the session for the process's
// lifetime.
func TestPlugTeardownClosesDialog(t *testing.T) {
	for i, tc := range []struct {
		name     string
		answer   bool
		teardown func(p *Plug, id room.CallID) error
	}{
		{"hangup answered", true, func(p *Plug, id room.CallID) error { return p.Hangup(id) }},
		{"hangup unanswered", false, func(p *Plug, id room.CallID) error { return p.Hangup(id) }},
		{"reject", false, func(p *Plug, id room.CallID) error { return p.Reject(id) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := 15930 + 4*i
			cfg := Config{SIPListen: "127.0.0.1:" + strconv.Itoa(port), SIPAdvertise: "127.0.0.1", RTPMin: 14000 + 100*i, RTPMax: 14099 + 100*i, OpusPT: 111, DTMFPT: 101}
			p, err := New(cfg, slog.Default())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			go p.Run(ctx)
			inbound := make(chan room.InboundCall, 1)
			p.OnInbound(func(ic room.InboundCall) { inbound <- ic })

			dc := fakeFS(t, ctx, port+1)
			dlg, err := dc.Invite(ctx, sip.Uri{User: "919000000004", Host: "127.0.0.1", Port: port}, []byte(fsOffer), sip.NewHeader("Content-Type", "application/sdp"))
			if err != nil {
				t.Fatal(err)
			}
			var ic room.InboundCall
			select {
			case ic = <-inbound:
			case <-time.After(2 * time.Second):
				t.Fatal("OnInbound never fired")
			}
			sess := p.get(ic.CallID).sess
			if tc.answer {
				leg, err := p.Answer(ic.CallID)
				if err != nil {
					t.Fatal(err)
				}
				defer leg.Source.Close()
				if err := dlg.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
					t.Fatal(err)
				}
				if err := dlg.Ack(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := p.ds.MatchDialogRequest(sess.InviteRequest); err != nil {
				t.Fatalf("dialog not cached before teardown: %v", err)
			}

			if err := tc.teardown(p, ic.CallID); err != nil {
				t.Fatal(err)
			}
			if _, err := p.ds.MatchDialogRequest(sess.InviteRequest); !errors.Is(err, sipgo.ErrDialogDoesNotExists) {
				t.Fatalf("dialog still cached after teardown (err=%v); it leaks", err)
			}
		})
	}
}

// An in-dialog re-INVITE (a session refresh, or a hold/media change) belongs to
// the call already up, not to a new caller: it must not reach OnInbound (which
// would run the DID/IVR again and overwrite the live call's entry), and the
// live call keeps going. A refresh with the same media gets our existing
// answer back; a media change we can't apply gets 488 with the session
// unchanged.
func TestPlugReInviteIsNotANewCall(t *testing.T) {
	cfg := Config{SIPListen: "127.0.0.1:15990", SIPAdvertise: "127.0.0.1", RTPMin: 14400, RTPMax: 14499, OpusPT: 111, DTMFPT: 101}
	p, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go p.Run(ctx)
	inbound := make(chan room.InboundCall, 2)
	p.OnInbound(func(ic room.InboundCall) { inbound <- ic })

	dc := fakeFS(t, ctx, 15991)
	dlg, err := dc.Invite(ctx, sip.Uri{User: "919000000005", Host: "127.0.0.1", Port: 15990}, []byte(fsOffer), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	ic := <-inbound
	leg, err := p.Answer(ic.CallID)
	if err != nil {
		t.Fatal(err)
	}
	defer leg.Source.Close()
	if err := dlg.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := dlg.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	answer := string(dlg.InviteResponse.Body())
	live := p.get(ic.CallID)

	reinvite := func(offer string) *sip.Response {
		t.Helper()
		req := sip.NewRequest(sip.INVITE, dlg.InviteResponse.Contact().Address)
		req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		req.SetBody([]byte(offer))
		res, err := dlg.Do(ctx, req)
		if err != nil {
			t.Fatalf("re-INVITE: %v", err)
		}
		return res
	}

	// Same media: a session refresh.
	if res := reinvite(fsOffer); res.StatusCode != sip.StatusOK || string(res.Body()) != answer {
		t.Fatalf("refresh re-INVITE: got %d %q, want 200 with the existing answer", res.StatusCode, res.Body())
	}
	// Moved media: not something the plug renegotiates.
	moved := strings.Replace(fsOffer, "m=audio 30000", "m=audio 30002", 1)
	if moved == fsOffer {
		t.Fatal("test offer has no m=audio 30000 line to move")
	}
	if res := reinvite(moved); res.StatusCode != sip.StatusNotAcceptableHere {
		t.Fatalf("media-change re-INVITE: got %d, want 488", res.StatusCode)
	}

	select {
	case again := <-inbound:
		t.Fatalf("re-INVITE surfaced as a new inbound call %+v", again)
	case <-time.After(200 * time.Millisecond):
	}
	if p.get(ic.CallID) != live {
		t.Fatal("re-INVITE replaced the live call's entry")
	}
	select {
	case <-leg.Done:
		t.Fatal("re-INVITE ended the live call")
	default:
	}
	go dlg.Bye(ctx)
	<-leg.Done
}

// A call a gateway pulled from the inbound queue names itself in X-Tring-Call,
// and a call refused as "not pulled here" gets a 503, which FreeSWITCH's
// tring_pull context parks again instead of hanging up (a plain reject is 480).
func TestPlugPulledHeaderAndRetryReject(t *testing.T) {
	cfg := Config{SIPListen: "127.0.0.1:15170", SIPAdvertise: "127.0.0.1", RTPMin: 12600, RTPMax: 12700, OpusPT: 111, DTMFPT: 101}
	p, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	got := make(chan room.InboundCall, 2)
	p.OnInbound(func(ic room.InboundCall) { got <- ic; _ = p.RejectRetry(ic.CallID) })

	ua, _ := sipgo.NewUA()
	client, _ := sipgo.NewClient(ua)
	contact := sip.ContactHeader{Address: sip.Uri{User: "fs", Host: "127.0.0.1", Port: 15171}}
	dc := sipgo.NewDialogClientCache(client, contact)
	invite := func(hdrs ...sip.Header) room.InboundCall {
		t.Helper()
		hdrs = append(hdrs, sip.NewHeader("Content-Type", "application/sdp"))
		dlg, err := dc.Invite(ctx, sip.Uri{User: "999", Host: "127.0.0.1", Port: 15170}, []byte(fsOffer), hdrs...)
		if err != nil {
			t.Fatal(err)
		}
		err = dlg.WaitAnswer(ctx, sipgo.AnswerOptions{})
		var dialogErr *sipgo.ErrDialogResponse
		if !errors.As(err, &dialogErr) || dialogErr.Res.StatusCode != sip.StatusServiceUnavailable {
			t.Fatalf("RejectRetry answered %v, want a 503", err)
		}
		return <-got
	}
	if ic := invite(sip.NewHeader(PulledHeader, "fs-uuid-1")); ic.Pulled != "fs-uuid-1" {
		t.Fatalf("Pulled = %q, want fs-uuid-1", ic.Pulled)
	}
	if ic := invite(); ic.Pulled != "" {
		t.Fatalf("Pulled = %q for an INVITE without the header", ic.Pulled)
	}
}
