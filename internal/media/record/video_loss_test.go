package record_test

import (
	"bytes"
	"encoding/binary"
	"os/exec"
	"testing"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"

	"github.com/shridarpatil/tring/internal/media/record"
)

const lossW, lossH, lossFrames, lossGOP = 160, 120, 30, 20

// vp8Clip encodes a moving test pattern (keyframes at 0 and lossGOP only) and
// returns its frames plus their decoded pictures.
func vp8Clip(t *testing.T) (frames [][]byte, pictures [][]byte) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	ivf, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=160x120:r=15", "-frames:v", "30",
		"-c:v", "libvpx", "-b:v", "400k", "-g", "20", "-keyint_min", "20", "-auto-alt-ref", "0", "-threads", "1", "-f", "ivf", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	for off := 32; off+12 <= len(ivf); {
		size := int(binary.LittleEndian.Uint32(ivf[off:]))
		frames = append(frames, ivf[off+12:off+12+size])
		off += 12 + size
	}
	if len(frames) != lossFrames {
		t.Fatalf("encoded %d frames, want %d", len(frames), lossFrames)
	}
	return frames, decodePictures(t, bytes.NewReader(ivf), "-f", "ivf", "-i", "-")
}

func decodePictures(t *testing.T, stdin *bytes.Reader, in ...string) [][]byte {
	t.Helper()
	cmd := exec.Command("ffmpeg", append(append([]string{"-v", "error"}, in...), "-fps_mode", "passthrough", "-f", "rawvideo", "-pix_fmt", "rgb24", "-")...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	raw, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	const n = lossW * lossH * 3
	var out [][]byte
	for ; len(raw) >= n; raw = raw[n:] {
		out = append(out, raw[:n])
	}
	return out
}

// packetize splits the clip into small RTP packets, several per frame. victim
// is the first inter frame after the opening keyframe spanning 3+ packets.
func packetize(t *testing.T, frames [][]byte) (pkts []*rtp.Packet, frameOf []int, victim int) {
	t.Helper()
	payloader := &codecs.VP8Payloader{}
	var seq uint16 = 65500 // wraps mid-clip
	for n, frame := range frames {
		payloads := payloader.Payload(100, frame)
		if victim == 0 && n > 0 && n < lossGOP-5 && len(payloads) >= 3 {
			victim = n
		}
		for i, payload := range payloads {
			seq++
			pkts = append(pkts, &rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: uint32(n * 6000), Marker: i == len(payloads)-1}, Payload: payload})
			frameOf = append(frameOf, n)
		}
	}
	if victim == 0 {
		t.Fatal("no multi-packet inter frame to damage")
	}
	return pkts, frameOf, victim
}

// recordClip feeds the packets to a recorder and decodes what it captured.
func recordClip(t *testing.T, pkts []*rtp.Packet) (pictures [][]byte, keyframeRequests int) {
	t.Helper()
	rec := record.New(t.TempDir(), "loss")
	rec.Label("agent", "agent")
	rec.Arm()
	for _, pkt := range pkts {
		need, err := rec.WriteVideoRTP("agent", "camera", "video/VP8", pkt)
		if err != nil {
			t.Fatal(err)
		}
		if need {
			keyframeRequests++
		}
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	tracks := rec.VideoTracks()
	if len(tracks) != 1 {
		t.Fatalf("captures = %d, want 1", len(tracks))
	}
	return decodePictures(t, nil, "-i", tracks[0].Path), keyframeRequests
}

// A lost packet must not leave damaged pictures in the recording: the broken
// frame and everything predicted from it are dropped until the next keyframe,
// and the recorder asks the publisher for that keyframe.
func TestVideoCaptureDropsFramesAfterPacketLoss(t *testing.T) {
	frames, clean := vp8Clip(t)
	pkts, frameOf, victim := packetize(t, frames)
	var sent []*rtp.Packet
	dropped := false
	for i, pkt := range pkts {
		// Lose a middle packet of the victim frame.
		if !dropped && frameOf[i] == victim && !pkt.Marker && frameOf[i-1] == victim {
			dropped = true
			continue
		}
		sent = append(sent, pkt)
	}
	got, requests := recordClip(t, sent)
	want := append(append([][]byte{}, clean[:victim]...), clean[lossGOP:]...)
	if len(got) != len(want) {
		t.Fatalf("recorded %d pictures, want %d (frames 0-%d and %d-%d)", len(got), len(want), victim-1, lossGOP, lossFrames-1)
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("recorded picture %d is damaged", i)
		}
	}
	if requests == 0 {
		t.Fatal("recorder never asked for a keyframe after the loss")
	}
}

// Packets that arrive out of order are put back in sequence, losing nothing.
func TestVideoCaptureReordersPackets(t *testing.T) {
	frames, clean := vp8Clip(t)
	pkts, frameOf, victim := packetize(t, frames)
	for i := 1; i < len(pkts); i++ {
		if frameOf[i] == victim && frameOf[i-1] == victim {
			pkts[i], pkts[i-1] = pkts[i-1], pkts[i]
			break
		}
	}
	got, _ := recordClip(t, pkts)
	if len(got) != len(clean) {
		t.Fatalf("recorded %d pictures, want %d", len(got), len(clean))
	}
	for i := range clean {
		if !bytes.Equal(got[i], clean[i]) {
			t.Fatalf("recorded picture %d is damaged", i)
		}
	}
}
