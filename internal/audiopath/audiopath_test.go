package audiopath

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestResolve(t *testing.T) {
	dir := t.TempDir()
	tenant, other := uuid.New(), uuid.New()
	mine := filepath.Join(dir, tenant.String(), "a.ogg")
	theirs := filepath.Join(dir, other.String(), "b.ogg")
	for _, f := range []string{mine, theirs, filepath.Join(dir, TTSDir, "h.ogg"), filepath.Join(dir, "loose.ogg")} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A link inside the tenant's folder pointing at another tenant's file.
	if err := os.Symlink(theirs, filepath.Join(dir, tenant.String(), "link.ogg")); err != nil {
		t.Fatal(err)
	}

	ok := map[string]string{
		mine:                                     mine,
		tenant.String() + "/a.ogg":               mine,
		dir + "/tts/h.ogg":                       filepath.Join(dir, TTSDir, "h.ogg"),
		"tts/h.ogg":                              filepath.Join(dir, TTSDir, "h.ogg"),
		dir + "/" + tenant.String() + "/new.ogg": filepath.Join(dir, tenant.String(), "new.ogg"), // not there yet
	}
	for ref, want := range ok {
		got, err := Resolve(dir, tenant, ref)
		if err != nil || got != want {
			t.Errorf("Resolve(%q) = %q, %v; want %q", ref, got, err, want)
		}
	}

	bad := []string{
		"",
		theirs,
		other.String() + "/b.ogg",
		dir + "/" + tenant.String() + "/../" + other.String() + "/b.ogg",
		"../../etc/passwd",
		"/etc/passwd",
		"loose.ogg",
		tenant.String(),
		dir,
		TTSDir,
		tenant.String() + "/link.ogg",
		"local_stream://moh",
		"https://example.com/a.ogg",
	}
	for _, ref := range bad {
		if got, err := Resolve(dir, tenant, ref); !errors.Is(err, ErrForbidden) {
			t.Errorf("Resolve(%q) = %q, %v; want ErrForbidden", ref, got, err)
		}
	}
	if _, err := Resolve(dir, uuid.Nil, "tts/h.ogg"); !errors.Is(err, ErrForbidden) {
		t.Errorf("nil tenant: err = %v", err)
	}
}
