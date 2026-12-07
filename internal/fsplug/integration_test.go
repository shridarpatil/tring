//go:build integration

// Run with: go test -tags=integration ./internal/fsplug/...
//
// Requires the Tring FreeSWITCH (the CI compose stack) on this host: ESL on
// TRING_INTEGRATION_FS_ADDR / TRING_INTEGRATION_FS_PASSWORD (as
// internal/freeswitch's integration tests). The test runs the plug on
// TRING_INTEGRATION_PLUG_SIP (default 127.0.0.1:5090) and, with no api or
// gateway running, collects the parked call itself over ESL. The fake carrier
// calls the external profile on the address FreeSWITCH reports over ESL.

package fsplug

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"

	"github.com/shridarpatil/tring/internal/freeswitch"
	"github.com/shridarpatil/tring/internal/media/room"
)

func intEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// TestCarrierCallRelaysG711: a G.711 carrier call through the real FreeSWITCH
// (public.xml parks it, tring_pull.xml bridges it) reaches the plug in the
// carrier's own law, carrying the X-Tring-Call header, both
// FreeSWITCH legs run that one codec (a relay, no transcode), and audio and the
// carrier's DTMF still get through.
func TestCarrierCallRelaysG711(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	plugSIP := intEnv("TRING_INTEGRATION_PLUG_SIP", "127.0.0.1:5090")
	plugIP, _, _ := net.SplitHostPort(plugSIP)
	esl := freeswitch.New(intEnv("TRING_INTEGRATION_FS_ADDR", "127.0.0.1:8021"), intEnv("TRING_INTEGRATION_FS_PASSWORD", "ClueCon"))
	// The external (carrier) profile binds the host's own address, not
	// loopback; the carrier sits on that address too.
	carrierIP := fsVar(ctx, t, esl, "tring_trunk_ip")
	fsSIP := carrierIP + ":" + fsVar(ctx, t, esl, "external_sip_port")

	// --- the plug, as the gateway runs it ---
	p, err := New(Config{SIPListen: plugSIP, SIPAdvertise: plugIP, RTPMin: 41000, RTPMax: 41100, OpusPT: 111, DTMFPT: 101}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	go p.Run(ctx)
	legs := make(chan *room.Leg, 1)
	pulled := make(chan string, 1)
	p.OnInbound(func(ic room.InboundCall) {
		pulled <- ic.Pulled
		leg, err := p.Answer(ic.CallID)
		if err != nil {
			t.Errorf("Answer: %v", err)
			return
		}
		legs <- leg
	})

	// --- the carrier: G.711 + RFC 2833 into FreeSWITCH's public context ---
	media, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(carrierIP)})
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	offer := "v=0\r\no=carrier 1 1 IN IP4 " + carrierIP + "\r\ns=-\r\nc=IN IP4 " + carrierIP + "\r\nt=0 0\r\n" +
		"m=audio " + strconv.Itoa(media.LocalAddr().(*net.UDPAddr).Port) + " RTP/AVP 0 101\r\n" +
		"a=rtpmap:0 PCMU/8000\r\na=rtpmap:101 telephone-event/8000\r\na=fmtp:101 0-16\r\na=ptime:20\r\n"
	ua, _ := sipgo.NewUA(sipgo.WithUserAgentHostname(carrierIP))
	client, _ := sipgo.NewClient(ua, sipgo.WithClientHostname(carrierIP))
	dc := sipgo.NewDialogClientCache(client, sip.ContactHeader{Address: sip.Uri{User: "carrier", Host: carrierIP}})
	host, port := splitHostPort(fsSIP)
	dlg, err := dc.Invite(ctx, sip.Uri{User: "912240000089", Host: host, Port: port}, []byte(offer),
		sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatalf("carrier INVITE: %v", err)
	}
	// The call rings parked; do what the api does when a gateway pulls it.
	parked := pullParked(ctx, t, esl, "912240000089", plugSIP)
	var leg *room.Leg
	select {
	case leg = <-legs:
	case <-ctx.Done():
		t.Fatal("the call never reached the plug")
	}
	if got := <-pulled; got != parked {
		t.Errorf("the plug's INVITE names call %q, want the parked call %q", got, parked)
	}
	if leg.Codec != room.PCMU {
		t.Fatalf("plug leg codec = %q, want the carrier's PCMU", leg.Codec)
	}
	if err := dlg.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatalf("carrier not answered: %v", err)
	}
	if err := dlg.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dlg.Bye(context.Background()) }()
	fsIP, fsPort, _, err := parseOffer(dlg.InviteResponse.Body())
	if err != nil {
		t.Fatal(err)
	}
	fsMedia := &net.UDPAddr{IP: net.ParseIP(fsIP), Port: fsPort}

	// Both FreeSWITCH legs (carrier and plug) run PCMU: nothing to transcode.
	// `show channels` reads FreeSWITCH's own DB, written asynchronously: a
	// channel's row is inserted when it's created and its codecs are filled in
	// by a later update, so poll until both legs have them, not just until both
	// rows exist.
	var chans []fsChannel
	for deadline := time.Now().Add(3 * time.Second); !codecsKnown(chans) && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		chans = fsChannels(ctx, t, esl)
	}
	if len(chans) < 2 {
		t.Fatalf("FreeSWITCH shows %d channels, want the carrier and plug legs", len(chans))
	}
	for _, c := range chans {
		t.Logf("channel %s: %s/%s", c.Name, c.ReadCodec, c.WriteCodec)
		if c.ReadCodec != "PCMU" || c.WriteCodec != "PCMU" {
			t.Errorf("channel %s runs %s/%s, want PCMU both ways (no transcode)", c.Name, c.ReadCodec, c.WriteCodec)
		}
	}

	// Audio both ways, relayed as PCMU.
	carrierGot := make(chan int, 1)
	go func() {
		n := 0
		buf := make([]byte, 1500)
		_ = media.SetReadDeadline(time.Now().Add(3 * time.Second))
		for n < 10 {
			k, err := media.Read(buf)
			if err != nil {
				break
			}
			var pkt rtp.Packet
			if pkt.Unmarshal(buf[:k]) == nil && pkt.PayloadType == 0 {
				n++
			}
		}
		carrierGot <- n
	}()
	silence := make([]byte, 160)
	for i := range silence {
		silence[i] = 0xFF // μ-law silence
	}
	for i := 0; i < 25; i++ {
		send(t, media, fsMedia, &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 0, SequenceNumber: uint16(i), Timestamp: uint32(i * 160), SSRC: 1}, Payload: silence})
		_ = leg.Write(&rtp.Packet{Payload: silence})
		time.Sleep(20 * time.Millisecond)
	}
	plugGot := 0
	var stamps []uint32
	for plugGot < 10 {
		got := make(chan *rtp.Packet, 1)
		go func() { pkt, _ := leg.Source.ReadRTP(); got <- pkt }()
		select {
		case pkt := <-got:
			plugGot++
			if pkt != nil {
				stamps = append(stamps, pkt.Timestamp)
			}
			continue
		case <-time.After(2 * time.Second):
		}
		break
	}
	if plugGot < 10 {
		t.Errorf("plug got %d packets from the carrier's audio, want ≥10", plugGot)
	}
	// G.711 runs on an 8 kHz RTP clock: 20 ms frames step the timestamp by 160,
	// which is what browsers in the room play the packets at. FreeSWITCH may
	// restart its timestamps on the second packet (marker bit set), so the
	// steady step is measured from there. FreeSWITCH stamps from its own 20 ms
	// timer, and the carrier here paces with time.Sleep: a frame that arrives a
	// tick late leaves a gap of whole frames (320, 480). That is a late frame,
	// not a wrong clock, so a step may be any whole number of frames as long as
	// the usual one is 160 (a 48 kHz clock would step 960 every time).
	steps, single := 0, 0
	for i := 2; i < len(stamps); i++ {
		d := stamps[i] - stamps[i-1]
		if d == 0 || d%160 != 0 {
			t.Errorf("plug's RTP timestamp stepped by %d (packets %d→%d, stamps %v), want a multiple of 160", d, i-1, i, stamps)
			break
		}
		steps++
		if d == 160 {
			single++
		}
	}
	if single*2 <= steps {
		t.Errorf("plug's RTP timestamp stepped by 160 in %d of %d steps (stamps %v), want most of them", single, steps, stamps)
	}
	if n := <-carrierGot; n < 10 {
		t.Errorf("carrier got %d G.711 packets from the plug's audio, want ≥10", n)
	}

	// The carrier's DTMF (RFC 2833 at 8 kHz) reaches the plug as a digit.
	for i := 0; i < 6; i++ {
		end := byte(0)
		if i >= 3 {
			end = 0x80
		}
		send(t, media, fsMedia, &rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: 101, Marker: i == 0, SequenceNumber: uint16(100 + i), Timestamp: 8000, SSRC: 1},
			Payload: []byte{5, end | 10, 0, byte(160 * (i + 1))},
		})
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case d := <-leg.DTMF:
		if d != "5" {
			t.Errorf("DTMF %q, want 5", d)
		}
	case <-time.After(3 * time.Second):
		t.Error("the carrier's DTMF never reached the plug")
	}
}

type fsChannel struct {
	UUID        string `json:"uuid"`
	Application string `json:"application"`
	Dest        string `json:"dest"`
	Name        string `json:"name"`
	ReadCodec   string `json:"read_codec"`
	WriteCodec  string `json:"write_codec"`
}

// pullParked waits for did's call to park, checks it is marked for the inbound
// queue, and moves it to the tring_pull context aimed at target: the api's
// part of a pull (internal/freeswitch bridgeToGateway). It returns the call's
// FreeSWITCH UUID.
func pullParked(ctx context.Context, t *testing.T, esl *freeswitch.Client, did, target string) string {
	t.Helper()
	var id string
	for deadline := time.Now().Add(5 * time.Second); id == "" && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		for _, c := range fsChannels(ctx, t, esl) {
			if c.Application == "park" && c.Dest == did {
				id = c.UUID
			}
		}
	}
	if id == "" {
		t.Fatalf("the call to %s never parked", did)
	}
	for name, want := range map[string]string{"tring_queue": "1", "tring_did": did, "tring_source": "phone"} {
		if got, err := esl.Command(ctx, "uuid_getvar", id+" "+name); err != nil || got != want {
			t.Errorf("parked call's %s = %q (%v), want %q", name, got, err, want)
		}
	}
	if _, err := esl.Command(ctx, "uuid_setvar_multi", id+" tring_target="+target+";tring_call="+id); err != nil {
		t.Fatal(err)
	}
	if _, err := esl.Command(ctx, "uuid_transfer", id+" tring_pull XML tring_pull"); err != nil {
		t.Fatal(err)
	}
	return id
}

// codecsKnown reports whether both legs are listed with their codecs filled in.
func codecsKnown(chans []fsChannel) bool {
	if len(chans) < 2 {
		return false
	}
	for _, c := range chans {
		if c.ReadCodec == "" || c.WriteCodec == "" {
			return false
		}
	}
	return true
}

// fsChannels lists FreeSWITCH's live channels.
func fsChannels(ctx context.Context, t *testing.T, esl *freeswitch.Client) []fsChannel {
	t.Helper()
	out, err := esl.Command(ctx, "show", "channels as json")
	if err != nil {
		t.Fatal(err)
	}
	var chans struct {
		Rows []fsChannel `json:"rows"`
	}
	if err := json.Unmarshal([]byte(out), &chans); err != nil {
		t.Fatalf("show channels: %v\n%s", err, out)
	}
	return chans.Rows
}

func fsVar(ctx context.Context, t *testing.T, esl *freeswitch.Client, name string) string {
	t.Helper()
	v, err := esl.Command(ctx, "global_getvar", name)
	if err != nil || v == "" {
		t.Fatalf("FreeSWITCH %s: %q, %v", name, v, err)
	}
	return v
}

func send(t *testing.T, conn *net.UDPConn, to *net.UDPAddr, pkt *rtp.Packet) {
	t.Helper()
	raw, err := pkt.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.WriteToUDP(raw, to); err != nil {
		t.Fatal(err)
	}
}
