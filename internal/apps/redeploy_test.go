package apps

import (
	"net"
	"os"
	"testing"
	"time"

	"xdev/internal/hostproc"
	"xdev/internal/store"
)

// TestHelperHoldPort is not a test: it is the "app" the test below runs — a
// process that listens on $PORT until it is killed, like any server.
func TestHelperHoldPort(t *testing.T) {
	if os.Getenv("XDEV_HELPER_HOLD_PORT") == "" {
		t.Skip("helper process")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("PORT"))
	if err != nil {
		os.Exit(1)
	}
	for {
		if c, err := ln.Accept(); err == nil {
			c.Close()
		}
	}
}

// TestRedeployRunningBinaryOnItsOwnPort: an upload to a running host-process
// binary restarts it. Two bugs made every redeploy fail with "port … already
// in use": the port check ran before the old process was stopped, and Stop
// waited only for the group leader — with a start command that keeps a shell
// in front (`./run.sh`, or `; true` here) that is the shell, while the server
// behind it is still holding the port.
func TestRedeployRunningBinaryOnItsOwnPort(t *testing.T) {
	svc, st, proj := editFixture(t)
	svc.sup = hostproc.NewSupervisor(t.TempDir())
	t.Setenv("XDEV_HELPER_HOLD_PORT", "1")
	t.Setenv("XDEV_TEST_BIN", os.Args[0])

	app, err := svc.Create(proj.ID, CreateOpts{Name: "api", Type: store.TypeBinary, Domain: "api.demo.test",
		StartCmd: `"$XDEV_TEST_BIN" -test.run=TestHelperHoldPort; true`})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { svc.sup.Stop(app.ID) })

	holding := func() bool {
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if !portFree(app.Port) {
				return true
			}
		}
		return false
	}
	// First upload starts it; the second arrives while it is running.
	for i, build := range []string{"v1", "v2"} {
		if _, err := svc.PushDeploy(app.ID, tarGzOf(t, map[string]string{"build.txt": build}), store.DeployPush); err != nil {
			t.Fatalf("upload %d: %v", i+1, err)
		}
		if !holding() {
			t.Fatalf("after upload %d the app is not listening on %d", i+1, app.Port)
		}
	}
	if got, _ := st.AppByID(app.ID); got.Status != store.AppRunning {
		t.Errorf("status = %q, want running", got.Status)
	}
}
