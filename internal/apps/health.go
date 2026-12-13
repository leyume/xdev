package apps

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"xdev/internal/runtime"
	"xdev/internal/store"
)

// Health is what xdev last saw an app doing, as opposed to its Status, which is
// what the last start or stop asked for. Status says "running" from the moment
// a start succeeds; Health says whether anything is actually answering.
type Health struct {
	State  string // one of the Health* values; "" = not checked (or nothing to check)
	Detail string // one line on why, shown beside the state
}

const (
	HealthUp          = "up"          // its process or containers run and its port answers
	HealthStarting    = "starting"    // just started; its port isn't answering yet
	HealthUnreachable = "unreachable" // running, but nothing answers where the proxy sends requests
	HealthDegraded    = "degraded"    // a stack with some of its containers down
)

const (
	healthEvery = 15 * time.Second
	// startGrace is how long a freshly started app may leave its port closed
	// before that counts as unreachable rather than starting: a dev server or
	// Octane takes a few seconds to bind, a first composer install much longer.
	startGrace = 90 * time.Second
	// opGrace keeps the watcher off an app for a moment after a start, stop or
	// deploy ends, so it never judges a stack that is still settling.
	opGrace = 20 * time.Second
)

// healthBook holds the last observation per app and which apps have a start,
// stop or deploy in flight. The zero value is ready to use.
type healthBook struct {
	mu      sync.Mutex
	seen    map[int64]Health
	busy    map[int64]int       // nested begin/end count (a restart is stop+start)
	doing   map[int64]string    // what the innermost running operation is: starting | stopping
	lastOp  map[int64]time.Time // when the last operation ended
	started map[int64]time.Time // when the app was last started
	boot    time.Time           // when watching began: everything counts as just started then
}

func (b *healthBook) init() {
	if b.seen == nil {
		b.seen, b.busy, b.doing = map[int64]Health{}, map[int64]int{}, map[int64]string{}
		b.lastOp, b.started = map[int64]time.Time{}, map[int64]time.Time{}
	}
}

// begin marks an operation on id as running ("starting" or "stopping"); end
// it with the returned func.
func (b *healthBook) begin(id int64, doing string) func() {
	b.mu.Lock()
	b.init()
	b.busy[id]++
	prev := b.doing[id]
	b.doing[id] = doing
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		b.busy[id]--
		b.doing[id] = prev
		if b.busy[id] <= 0 {
			delete(b.busy, id)
			delete(b.doing, id)
		}
		b.lastOp[id] = time.Now()
		b.mu.Unlock()
	}
}

func (b *healthBook) markStarted(id int64) {
	b.mu.Lock()
	b.init()
	b.started[id] = time.Now()
	delete(b.seen, id) // a fresh start has no verdict yet
	b.mu.Unlock()
}

// settling reports whether id has an operation running or just finished.
func (b *healthBook) settling(id int64, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	return b.busy[id] > 0 || now.Sub(b.lastOp[id]) < opGrace
}

func (b *healthBook) set(id int64, h Health) {
	b.mu.Lock()
	b.init()
	if h.State == "" {
		delete(b.seen, id)
	} else {
		b.seen[id] = h
	}
	b.mu.Unlock()
}

func (b *healthBook) get(id int64) Health {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	return b.seen[id]
}

func (b *healthBook) startedAt(id int64) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	if t := b.started[id]; t.After(b.boot) {
		return t
	}
	return b.boot
}

// Busy reports what is being done to app id right now — "starting" or
// "stopping" — or "" when nothing is.
func (s *Service) Busy(id int64) string {
	s.health.mu.Lock()
	defer s.health.mu.Unlock()
	s.health.init()
	return s.health.doing[id]
}

// Health returns what the watcher last saw of app id ("" State when it has not
// looked, or the app is stopped).
func (s *Service) Health(id int64) Health { return s.health.get(id) }

// RunStatusWatch checks every app that should be running until ctx ends. A
// stack whose containers died, or a dev server that crashed, turns its status
// to error (with an event saying so) instead of staying green; one that comes
// back on its own turns running again. Apps that run but whose port stays
// closed are reported as unreachable — the 502 the proxy is serving.
func (s *Service) RunStatusWatch(ctx context.Context) {
	s.health.mu.Lock()
	s.health.boot = time.Now()
	s.health.mu.Unlock()
	t := time.NewTicker(healthEvery)
	defer t.Stop()
	for {
		s.checkHealth(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// checkHealth is one pass of RunStatusWatch.
func (s *Service) checkHealth(ctx context.Context) {
	projects, err := s.store.ListProjects()
	if err != nil {
		return
	}
	ps := map[runtime.Engine]map[string][]ctrState{} // one engine query per pass
	now := time.Now()
	for _, p := range projects {
		apps, err := s.store.ListAppsByProject(p.ID)
		if err != nil {
			continue
		}
		for _, a := range apps {
			if a.Status == store.AppStopped {
				s.health.set(a.ID, Health{})
				continue
			}
			if s.health.settling(a.ID, now) || s.Deploying(a.ID) {
				continue
			}
			s.checkApp(ctx, a, p, ps, now)
		}
	}
}

func (s *Service) checkApp(ctx context.Context, a store.App, p store.Project, ps map[runtime.Engine]map[string][]ctrState, now time.Time) {
	alive, h := s.observe(ctx, a, p, ps)
	if alive == nil {
		s.health.set(a.ID, h)
		return // nothing to check (proxy, shared WordPress) or the engine didn't answer
	}
	switch {
	case a.Status == store.AppRunning && !*alive:
		s.store.SetAppStatus(a.ID, store.AppError)
		s.store.AddEvent(p.ID, a.ID, "warn", a.Name+" stopped unexpectedly"+suffix(h.Detail))
		log.Printf("app %s/%s stopped unexpectedly%s", p.Slug, a.Slug, suffix(h.Detail))
		s.health.set(a.ID, Health{})
		return
	case a.Status == store.AppError && *alive:
		s.store.SetAppStatus(a.ID, store.AppRunning)
		s.store.AddEvent(p.ID, a.ID, "info", a.Name+" is running again")
	case !*alive:
		s.health.set(a.ID, Health{})
		return
	}
	if h.State == "" && a.Port > 0 && !portAnswers(a.Port) {
		h = Health{State: HealthUnreachable, Detail: "nothing answers on port " + strconv.Itoa(a.Port)}
		if now.Sub(s.health.startedAt(a.ID)) < startGrace {
			h = Health{State: HealthStarting, Detail: "waiting for port " + strconv.Itoa(a.Port)}
		}
	}
	if h.State == "" {
		h.State = HealthUp
	}
	s.health.set(a.ID, h)
}

// observe reports whether the app's process or containers are running (nil =
// unknown or not applicable) and any finding short of "down".
func (s *Service) observe(ctx context.Context, a store.App, p store.Project, ps map[runtime.Engine]map[string][]ctrState) (*bool, Health) {
	yes, no := true, false
	switch {
	case a.IsProxy() || a.IsSharedWP():
		return nil, Health{}
	case a.Type == store.TypeStatic && a.ServeMode == store.ServeStatic:
		// Files served by the proxy: no process. The folder going missing is the
		// one way it breaks (a repo moved, a build output deleted).
		dir := s.servedDir(a, p)
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			return &yes, Health{State: HealthUnreachable, Detail: "the served folder " + dir + " is missing"}
		}
		return &yes, Health{State: HealthUp}
	case a.IsHostProc():
		if s.sup != nil && s.sup.Running(a.ID) {
			return &yes, Health{}
		}
		return &no, Health{Detail: "its process exited — see Logs"}
	}
	engine := runtime.Engine(a.Runtime)
	if engine == "" && s.sel != nil {
		engine = s.sel.Current()
	}
	if engine == "" {
		return nil, Health{}
	}
	byProject, ok := ps[engine]
	if !ok {
		byProject = engineStates(ctx, engine)
		ps[engine] = byProject
	}
	if byProject == nil {
		return nil, Health{} // engine unreachable: say nothing rather than guess
	}
	ctrs := byProject[p.Slug+"_"+a.Slug]
	var up int
	var down []string
	for _, c := range ctrs {
		switch {
		case c.State == "running":
			up++
		case c.failed():
			down = append(down, c.Name+" "+strings.ToLower(c.Status))
		}
	}
	if up == 0 {
		detail := "no container is running"
		if len(down) > 0 {
			detail = down[0]
		}
		return &no, Health{Detail: detail}
	}
	if len(down) > 0 {
		return &yes, Health{State: HealthDegraded, Detail: strings.Join(down, "; ")}
	}
	return &yes, Health{}
}

// servedDir is the folder a serve-mode app's files come from — the same path
// store.ProxyRoutes hands the proxy.
func (s *Service) servedDir(a store.App, p store.Project) string {
	base := a.SourceDir
	if base == "" {
		base = filepath.Join(p.Dir, a.Slug)
	}
	return filepath.Join(base, a.RootDir)
}

// ctrState is one container from `<engine> ps -a`.
type ctrState struct {
	Name, State, Status string
}

// failed reports a container that is down for a reason: crashed (non-zero
// exit), restart-looping, or dead. A one-shot container that exited 0 (a
// migration or setup step) is finished, not failed.
func (c ctrState) failed() bool {
	switch c.State {
	case "restarting", "dead":
		return true
	case "exited":
		return !strings.Contains(c.Status, "(0)")
	}
	return false
}

// engineStates lists every container by compose project. nil when the engine
// cannot be asked.
func engineStates(ctx context.Context, engine runtime.Engine) map[string][]ctrState {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := runtime.Exec(ctx, engine, "ps", "-a", "--format",
		`{{.Label "com.docker.compose.project"}}	{{.Names}}	{{.State}}	{{.Status}}`)
	if err != nil {
		return nil
	}
	return parseStates(out)
}

func parseStates(out string) map[string][]ctrState {
	res := map[string][]ctrState{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 4 || f[0] == "" || f[0] == "<no value>" {
			continue
		}
		res[f[0]] = append(res[f[0]], ctrState{Name: f[1], State: strings.ToLower(f[2]), Status: f[3]})
	}
	return res
}

// portAnswers reports whether something accepts connections on the loopback port.
func portAnswers(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func suffix(detail string) string {
	if detail == "" {
		return ""
	}
	return fmt.Sprintf(" (%s)", detail)
}
