package api

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

// Saves reject audio the tenant may not play; which paths those are is
// audiopath's job (and tested there), so these only check the wiring.
func TestFlowAndTeamAudioChecks(t *testing.T) {
	s := &Server{audioDir: "/disk"}
	own := uuid.New()
	other := uuid.New().String()
	flow := func(key, ref string) json.RawMessage {
		b, _ := json.Marshal(map[string]any{"nodes": []any{
			map[string]any{"id": "start", "type": "start"},
			map[string]any{"id": "n1", "type": "menu", "config": map[string]any{key: ref}},
		}})
		return b
	}

	for _, ref := range []string{"/disk/" + own.String() + "/x.ogg", own.String() + "/x.ogg", "/disk/tts/abc.ogg", ""} {
		for _, key := range []string{"audio_file", "invalid_audio_file"} {
			if err := s.checkFlowAudio(own, flow(key, ref)); err != nil {
				t.Errorf("%s=%q rejected: %v", key, ref, err)
			}
		}
		if !s.validMohSound(own, ref) {
			t.Errorf("moh_sound %q rejected", ref)
		}
	}
	for _, ref := range []string{"/disk/" + other + "/x.ogg", other + "/x.ogg", "/etc/passwd", "../x.ogg", "/disk/x.ogg"} {
		for _, key := range []string{"audio_file", "invalid_audio_file"} {
			if err := s.checkFlowAudio(own, flow(key, ref)); err == nil {
				t.Errorf("%s=%q accepted", key, ref)
			}
		}
		if s.validMohSound(own, ref) {
			t.Errorf("moh_sound %q accepted", ref)
		}
	}
	// Prompts can't be streams; team hold music may be (played as silence).
	if err := s.checkFlowAudio(own, flow("audio_file", "local_stream://moh")); err == nil {
		t.Error("stream URL accepted as a prompt")
	}
	if !s.validMohSound(own, "local_stream://moh") {
		t.Error("stream URL rejected as hold music")
	}
}
