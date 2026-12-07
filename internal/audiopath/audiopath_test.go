package audiopath

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func TestKey(t *testing.T) {
	tenant := uuid.New()
	other := uuid.New()
	const dir = "/var/lib/tring/sounds"
	for ref, want := range map[string]string{
		dir + "/" + tenant.String() + "/a.ogg":           tenant.String() + "/a.ogg",
		tenant.String() + "/a.ogg":                       tenant.String() + "/a.ogg",
		dir + "/" + tenant.String() + "/campaigns/c.ogg": tenant.String() + "/campaigns/c.ogg",
		dir + "/tts/hash.ogg":                            "tts/hash.ogg",
		"tts/hash.ogg":                                   "tts/hash.ogg",
		dir + "/" + tenant.String() + "/x/../a.ogg":      tenant.String() + "/a.ogg",
	} {
		if got, err := Key(dir, tenant, ref); err != nil || got != want {
			t.Errorf("Key(%q) = %q, %v; want %q", ref, got, err, want)
		}
	}
	for _, ref := range []string{
		"", dir + "/" + other.String() + "/a.ogg", other.String() + "/a.ogg",
		dir + "/" + tenant.String() + "/../" + other.String() + "/a.ogg",
		"../../etc/passwd", "/etc/passwd", dir + "/stray.ogg", dir + "/" + tenant.String(), dir + "/tts",
		"local_stream://moh", "https://example.com/a.ogg",
	} {
		if got, err := Key(dir, tenant, ref); !errors.Is(err, ErrForbidden) {
			t.Errorf("Key(%q) = %q, %v; want ErrForbidden", ref, got, err)
		}
	}
	if _, err := Key(dir, uuid.Nil, "tts/hash.ogg"); !errors.Is(err, ErrForbidden) {
		t.Errorf("Key with no tenant: %v, want ErrForbidden", err)
	}
}

func TestOwner(t *testing.T) {
	tenant := uuid.New()
	if got, err := Owner(tenant.String() + "/campaigns/c.ogg"); err != nil || got != tenant {
		t.Errorf("Owner of a tenant file = %v, %v", got, err)
	}
	if got, err := Owner("tts/hash.ogg"); err != nil || got != uuid.Nil {
		t.Errorf("Owner of a synthesized file = %v, %v; want no tenant", got, err)
	}
	for _, key := range []string{
		"", "a.ogg", "tts", tenant.String(), "music/a.ogg", "/" + tenant.String() + "/a.ogg",
		"../" + tenant.String() + "/a.ogg", tenant.String() + "/../tts/a.ogg", tenant.String() + "//a.ogg",
		strings.ToUpper(tenant.String()) + "/a.ogg", uuid.Nil.String() + "/a.ogg",
	} {
		if got, err := Owner(key); !errors.Is(err, ErrForbidden) {
			t.Errorf("Owner(%q) = %v, %v; want ErrForbidden", key, got, err)
		}
	}
}
