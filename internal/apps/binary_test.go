package apps

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xdev/internal/store"
)

// TestBinaryCreatedEmptyWaitsForUpload: a binary app with no code is laid out
// but not started (there is nothing to run until CI's first upload), in both
// modes, and each mode lands where its deploys expect it.
func TestBinaryCreatedEmptyWaitsForUpload(t *testing.T) {
	svc, _, proj := editFixture(t)

	direct, err := svc.Create(proj.ID, CreateOpts{Name: "api", Type: store.TypeBinary, Domain: "api.demo.test"})
	if err != nil {
		t.Fatalf("create direct: %v", err)
	}
	if !direct.IsHostProc() || direct.StartCmd != "./app" || direct.Status != store.AppStopped {
		t.Errorf("direct binary = hostproc %v, start %q, status %q", direct.IsHostProc(), direct.StartCmd, direct.Status)
	}
	if target, err := svc.PushTarget(direct.ID); err != nil || target != filepath.Join(proj.Dir, "api") {
		t.Errorf("direct push target = %q (%v)", target, err)
	}

	boxed, err := svc.Create(proj.ID, CreateOpts{Name: "api2", Type: store.TypeBinary, Domain: "api2.demo.test",
		ServeMode: store.ServeContainer, StartCmd: "SERVER_PORT=$PORT ./bpm-api"})
	if err != nil {
		t.Fatalf("create container: %v", err)
	}
	if boxed.IsHostProc() || !boxed.IsBinaryContainer() || boxed.ComposePath == "" || boxed.Status != store.AppStopped {
		t.Errorf("container binary = %+v", boxed)
	}
	compose, _ := os.ReadFile(boxed.ComposePath)
	// $ doubled, or compose would substitute PORT itself (to nothing).
	if !strings.Contains(string(compose), `"SERVER_PORT=$$PORT ./bpm-api"`) || !strings.Contains(string(compose), "busybox") {
		t.Errorf("compose:\n%s", compose)
	}
	if _, err := os.Stat(filepath.Join(proj.Dir, "api2", "_", ".env")); err != nil {
		t.Errorf("_/.env missing — compose's env_file would refuse to start: %v", err)
	}
	if target, err := svc.PushTarget(boxed.ID); err != nil || target != filepath.Join(proj.Dir, "api2", "app") {
		t.Errorf("container push target = %q (%v)", target, err)
	}

	// Built by CI, never from a repository on this host.
	if _, err := svc.Create(proj.ID, CreateOpts{Name: "api3", Type: store.TypeBinary, ServeMode: store.ServeContainer,
		Git: GitOpts{URL: "owner/repo"}}); err == nil {
		t.Error("a container binary accepted a repository")
	}
}

// TestBinaryPushKeepsEnv: a direct binary's upload replaces its folder, but
// its .env is settings, not build output, so it survives.
func TestBinaryPushKeepsEnv(t *testing.T) {
	app := store.App{Type: store.TypeBinary, ServeMode: store.ServeCommand}
	target, staging := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(target, ".env"), []byte("DATABASE_URL=x"), 0o600)
	if err := carryOverDBEnv(app, target, staging); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(staging, ".env")); string(b) != "DATABASE_URL=x" {
		t.Errorf("staged .env = %q", b)
	}
}
