package apps

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xdev/internal/hostproc"
	"xdev/internal/runtime"
	"xdev/internal/store"
)

// TestParseStatesAndFailed: a crashed or restart-looping container counts as
// down; a one-shot container that exited 0 is finished, not failed.
func TestParseStatesAndFailed(t *testing.T) {
	out := "demo_api\tdemo_api_app\trunning\tUp 2 hours\n" +
		"demo_api\tdemo_api_migrate\texited\tExited (0) 1 hour ago\n" +
		"demo_api\tdemo_api_queue\texited\tExited (137) 3 minutes ago\n" +
		"\tloose\trunning\tUp 1 day\n" +
		"demo_web\tdemo_web_app\trestarting\tRestarting (1) 5 seconds ago\n"
	got := parseStates(out)
	if len(got["demo_api"]) != 3 || len(got["demo_web"]) != 1 || len(got) != 2 {
		t.Fatalf("parseStates = %+v", got)
	}
	want := map[string]bool{"demo_api_app": false, "demo_api_migrate": false, "demo_api_queue": true}
	for _, c := range got["demo_api"] {
		if c.failed() != want[c.Name] {
			t.Errorf("%s failed() = %v, want %v", c.Name, c.failed(), want[c.Name])
		}
	}
	if !got["demo_web"][0].failed() {
		t.Error("a restarting container should count as failed")
	}
}

// TestHealthTransitions walks the watcher through what it is for: a command app
// whose process is gone turns from running to error with an event; one that is
// running again turns back; and a served folder that disappears is reported.
func TestHealthTransitions(t *testing.T) {
	svc, st, proj := editFixture(t)
	svc.sup = hostproc.NewSupervisor(t.TempDir())
	ctx := context.Background()
	ps := map[runtime.Engine]map[string][]ctrState{}

	// A command app marked running, with no process behind it: it crashed.
	cmd := hostAppIn(t, svc, st, proj, "dev", "", store.ServeCommand)
	st.SetAppStatus(cmd.ID, store.AppRunning)
	cmd, _ = st.AppByID(cmd.ID)
	svc.checkApp(ctx, cmd, proj, ps, time.Now())
	if got, _ := st.AppByID(cmd.ID); got.Status != store.AppError {
		t.Fatalf("crashed app status = %q, want error", got.Status)
	}
	evs, _ := st.ListEventsByProject(proj.ID, 5)
	if len(evs) == 0 || !strings.Contains(evs[0].Message, "stopped unexpectedly") {
		t.Errorf("no 'stopped unexpectedly' event: %+v", evs)
	}

	// The same app with a live process (and a port that answers) is running again.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	st.SetAppPort(cmd.ID, port)
	if err := svc.sup.Start(cmd.ID, "dev", t.TempDir(), "sleep 30", nil); err != nil {
		t.Fatalf("start process: %v", err)
	}
	defer svc.sup.Stop(cmd.ID)
	cmd, _ = st.AppByID(cmd.ID)
	svc.checkApp(ctx, cmd, proj, ps, time.Now())
	if got, _ := st.AppByID(cmd.ID); got.Status != store.AppRunning {
		t.Errorf("recovered app status = %q, want running", got.Status)
	}
	if h := svc.Health(cmd.ID); h.State != HealthUp {
		t.Errorf("health = %+v, want up", h)
	}

	// Port closed long after start: unreachable. Just started: starting.
	ln.Close()
	cmd, _ = st.AppByID(cmd.ID)
	svc.checkApp(ctx, cmd, proj, ps, time.Now().Add(startGrace+time.Minute))
	if h := svc.Health(cmd.ID); h.State != HealthUnreachable {
		t.Errorf("closed port health = %+v, want unreachable", h)
	}
	svc.health.markStarted(cmd.ID)
	svc.checkApp(ctx, cmd, proj, ps, time.Now())
	if h := svc.Health(cmd.ID); h.State != HealthStarting {
		t.Errorf("fresh start health = %+v, want starting", h)
	}

	// A served folder that goes missing.
	web := hostAppIn(t, svc, st, proj, "web", "", store.ServeStatic)
	st.SetAppStatus(web.ID, store.AppRunning)
	web, _ = st.AppByID(web.ID)
	if err := os.RemoveAll(filepath.Join(proj.Dir, "web")); err != nil {
		t.Fatal(err)
	}
	svc.checkApp(ctx, web, proj, ps, time.Now())
	if h := svc.Health(web.ID); h.State != HealthUnreachable || !strings.Contains(h.Detail, "missing") {
		t.Errorf("missing folder health = %+v, want unreachable/missing", h)
	}
}
