package sfu_test

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"github.com/shridarpatil/tring/internal/media/room"
	"github.com/shridarpatil/tring/internal/media/sfu"
)

// offerSink captures the server's offers without answering them.
type offerSink struct {
	mu     sync.Mutex
	offers []string
}

func (o *offerSink) SendOffer(sdp string) error {
	o.mu.Lock()
	o.offers = append(o.offers, sdp)
	o.mu.Unlock()
	return nil
}
func (o *offerSink) SendCandidate(webrtc.ICECandidateInit) error { return nil }

// micFormats joins a peer to roomID and returns the payload types the server
// offers for its mic (the first audio m-line), in offer order.
func micFormats(t *testing.T, s *sfu.SFU, roomID room.RoomID) []string {
	t.Helper()
	sig := &offerSink{}
	p, err := s.Join(roomID, "agent", sig)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	t.Cleanup(func() { s.Leave(roomID, "agent") })
	p.Negotiate()
	sig.mu.Lock()
	defer sig.mu.Unlock()
	if len(sig.offers) == 0 {
		t.Fatal("no offer sent")
	}
	var desc sdp.SessionDescription
	if err := desc.Unmarshal([]byte(sig.offers[0])); err != nil {
		t.Fatalf("parse offer: %v", err)
	}
	for _, md := range desc.MediaDescriptions {
		if md.MediaName.Media == "audio" {
			return md.MediaName.Formats
		}
	}
	t.Fatal("offer has no audio m-line")
	return nil
}

// A web room still offers Opus first: registering G.711 must not move web
// calls off Opus.
func TestWebRoomOffersOpusFirst(t *testing.T) {
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(micFormats(t, s, "web"), " ")
	if got != "111 8 0" {
		t.Fatalf("mic formats = %q, want Opus then PCMA then PCMU (111 8 0)", got)
	}
}

// A phone room offers the mic only its law, so the browser must answer it.
func TestPhoneRoomOffersOnlyItsLaw(t *testing.T) {
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for c, want := range map[room.Codec]string{room.PCMA: "8", room.PCMU: "0"} {
		id := room.RoomID("phone-" + string(c))
		s.SetRoomCodec(id, c)
		if got := strings.Join(micFormats(t, s, id), " "); got != want {
			t.Fatalf("%s room: mic formats = %q, want %q", c, got, want)
		}
		s.SetRoomCodec(id, room.Opus)
		if s.RoomCodec(id) != room.Opus {
			t.Fatalf("%s room: codec not cleared", c)
		}
	}
}

// Two browsers in a PCMA room: the mic negotiates PCMA and the SFU forwards it
// to the other browser as PCMA, untouched.
func TestPhoneRoomForwardsPCMABetweenBrowsers(t *testing.T) {
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s.SetRoomCodec("call", room.PCMA)
	var closers []func()
	defer func() {
		for _, c := range closers {
			c()
		}
	}()
	a := newClient(t, s, clientAPI(t), "call", "a", &closers)
	b := newClient(t, s, clientAPI(t), "call", "b", &closers)

	got := make(chan webrtc.RTPCodecParameters, 1)
	b.pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if _, _, err := tr.ReadRTP(); err == nil {
			select {
			case got <- tr.Codec():
			default:
			}
		}
	})
	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMA, ClockRate: 8000}, "audio", "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pc.AddTrack(track); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		frame := make([]byte, 160)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				_ = track.WriteSample(media.Sample{Data: frame, Duration: 20 * time.Millisecond})
			}
		}
	}()
	a.connect()
	b.connect()

	select {
	case c := <-got:
		if c.MimeType != webrtc.MimeTypePCMA || c.PayloadType != 8 {
			t.Fatalf("b received %s PT %d, want PCMA PT 8", c.MimeType, c.PayloadType)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("b received no audio")
	}
}

// ptSource is a slowSource that sends payload type pt.
type ptSource struct {
	*slowSource
	pt uint8
}

func (p ptSource) ReadRTP() (*rtp.Packet, error) {
	pkt, err := p.slowSource.ReadRTP()
	if pkt != nil {
		pkt.PayloadType = p.pt
	}
	return pkt, err
}

// A G.711 port steps its timestamps on the 8 kHz clock and never forwards a
// frame in another codec (it would play as noise).
func TestPCMAPortSteps160AndDropsOtherCodecs(t *testing.T) {
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s.SetRoomCodec("call", room.PCMA)
	out := &pktCollector{}
	leg := ptSource{&slowSource{id: "phone-leg", mark: 0xCC, total: 200}, 8}
	if err := s.AttachPort("call", leg, room.PCMA, out.write); err != nil {
		t.Fatal(err)
	}
	stray := ptSource{&slowSource{id: "opus", mark: 0xBB, total: 30}, 111}
	if err := s.InjectSource("call", stray, opusCap()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond) // the stray source runs out
	if out.count() != 0 {
		t.Fatalf("port forwarded %d Opus packets to a PCMA leg", out.count())
	}

	agent := ptSource{&slowSource{id: "agent", mark: 0xAA, total: 50}, 8}
	if err := s.InjectSource("call", agent, sfu.AudioCapability(room.PCMA)); err != nil {
		t.Fatal(err)
	}
	waitCount(t, out, 10, "port hears the PCMA agent")
	out.mu.Lock()
	defer out.mu.Unlock()
	for i := 1; i < len(out.pkts); i++ {
		if d := out.pkts[i].Timestamp - out.pkts[i-1].Timestamp; d != 160 {
			t.Fatalf("timestamp step = %d, want 160", d)
		}
		if out.pkts[i].PayloadType != 8 {
			t.Fatalf("payload type = %d, want 8", out.pkts[i].PayloadType)
		}
	}
}

// pushSource is a room.PushSource that records whether ReadRTP was used.
type pushSource struct {
	id    room.ParticipantID
	push  chan func(*rtp.Packet)
	reads atomic.Int32
}

func (p *pushSource) ID() room.ParticipantID { return p.id }
func (p *pushSource) ReadRTP() (*rtp.Packet, error) {
	p.reads.Add(1)
	select {} // a push source is never drained
}
func (p *pushSource) Close() error                  { return nil }
func (p *pushSource) PushTo(push func(*rtp.Packet)) { p.push <- push }

type sinkRecorder struct{ n atomic.Int32 }

func (s *sinkRecorder) WriteRTP(room.ParticipantID, *rtp.Packet) error { s.n.Add(1); return nil }
func (s *sinkRecorder) Close() error                                   { return nil }

// A source that can push is handed InjectPush's forwarder instead of getting
// a copy goroutine: ReadRTP is never called, and pushed packets reach sinks.
func TestInjectSourceUsesPushSource(t *testing.T) {
	s, err := sfu.New(sfu.Config{})
	if err != nil {
		t.Fatal(err)
	}
	src := &pushSource{id: "leg", push: make(chan func(*rtp.Packet), 1)}
	sink := &sinkRecorder{}
	s.AddSink("r1", "leg", sink)
	if err := s.InjectSource("r1", src, sfu.AudioCapability(room.PCMU)); err != nil {
		t.Fatal(err)
	}
	var push func(*rtp.Packet)
	select {
	case push = <-src.push:
	case <-time.After(time.Second):
		t.Fatal("PushTo not called")
	}
	for i := range 5 {
		push(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 0, SequenceNumber: uint16(i)}, Payload: []byte{1}})
	}
	if n := sink.n.Load(); n != 5 {
		t.Fatalf("sink got %d packets, want 5", n)
	}
	time.Sleep(20 * time.Millisecond)
	if n := src.reads.Load(); n != 0 {
		t.Fatalf("ReadRTP called %d times on a push source", n)
	}
}

// mungedAnswerer is a client that rewrites its Opus fmtp before answering, as
// a browser does with its own receive parameters, and records whether the SFU
// accepted the answer.
type mungedAnswerer struct {
	*client
	fmtp      string
	answerErr chan error
}

func (m *mungedAnswerer) SendOffer(offer string) error {
	if err := m.setRemote(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return err
	}
	answer, err := m.pc.CreateAnswer(nil)
	if err != nil {
		return err
	}
	if err := m.pc.SetLocalDescription(answer); err != nil {
		return err
	}
	lines := strings.Split(answer.SDP, "\r\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "a=fmtp:111 ") {
			lines[i] = "a=fmtp:111 " + m.fmtp
		}
	}
	err = m.server.HandleAnswer(strings.Join(lines, "\r\n"))
	m.answerErr <- err
	return err
}

// A browser that answers Opus with its own playback/capture rates (Firefox
// sends maxplaybackrate=48000) must still get Opus: the IVR prompt and hold
// music already in the room are Opus tracks, and a peer that dropped Opus
// can't receive them ("codec is not supported by remote").
func TestWebRoomAcceptsBrowserOpusRates(t *testing.T) {
	for name, fmtp := range map[string]string{
		"firefox": "maxplaybackrate=48000;stereo=1;useinbandfec=1",
		"capture": "minptime=10;useinbandfec=1;sprop-maxcapturerate=48000",
	} {
		t.Run(name, func(t *testing.T) {
			s, err := sfu.New(sfu.Config{})
			if err != nil {
				t.Fatal(err)
			}
			roomID := room.RoomID("web-" + name)
			ivr := &slowSource{id: "ivr", mark: 0xAA, total: 100}
			if err := s.InjectSource(roomID, ivr, sfu.AudioCapability(room.Opus)); err != nil {
				t.Fatal(err)
			}
			pc, err := clientAPI(t).NewPeerConnection(webrtc.Configuration{})
			if err != nil {
				t.Fatal(err)
			}
			defer pc.Close()
			m := &mungedAnswerer{client: &client{t: t, pc: pc}, fmtp: fmtp, answerErr: make(chan error, 4)}
			p, err := s.Join(roomID, "caller", m)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Leave(roomID, "caller")
			m.server = p
			p.Negotiate()
			select {
			case err := <-m.answerErr:
				if err != nil {
					t.Fatalf("answer refused: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("no answer")
			}
		})
	}
}
