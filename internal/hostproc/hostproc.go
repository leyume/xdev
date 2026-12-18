// Package hostproc supervises static apps that run directly on the host (with
// the system's Node) instead of in a container. It spawns each app as a child
// process in its own process group, captures its output to a log file, and
// kills the whole group on stop — so an `npm`→`node` tree goes down cleanly.
//
// Only command-mode static apps have a process here; serve-mode static apps are
// file-served by Caddy and never start a process. xdev targets macOS and Linux,
// so the Unix process-group calls below are always available.
package hostproc

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// stopGrace is how long a process gets to exit after SIGTERM before SIGKILL.
const stopGrace = 5 * time.Second

// Supervisor tracks the running host processes, keyed by app id.
type Supervisor struct {
	runDir string // where per-app log files live (under the data dir)
	mu     sync.Mutex
	procs  map[int64]*proc
}

type proc struct {
	cmd  *exec.Cmd
	done chan struct{} // closed once the process has been reaped
}

// NewSupervisor creates a Supervisor that writes logs under runDir.
func NewSupervisor(runDir string) *Supervisor {
	return &Supervisor{runDir: runDir, procs: map[int64]*proc{}}
}

// Has reports whether a toolchain binary (node, go, …) is on PATH.
func Has(bin string) bool {
	_, err := exec.LookPath(bin)
	return err == nil
}

// Start launches command for app id as a supervised background process, with
// its working directory set to dir and the given environment (env should be the
// full environment, e.g. os.Environ() plus PORT/HOST). Output is written to the
// app's log file (named after name, e.g. "<project>_<app>"). Any prior process
// for the same id is stopped first, so Start is idempotent (acts as restart).
func (s *Supervisor) Start(id int64, name, dir, command string, env []string) error {
	s.Stop(id)

	if err := os.MkdirAll(s.runDir, 0o755); err != nil {
		return err
	}
	// O_TRUNC because each start begins a fresh log, and O_APPEND because the
	// file can be truncated *underneath* this process later (ClearLogs). Without
	// O_APPEND the writer keeps the offset it had reached, so the next line after
	// a clear lands at that offset and the file gets a hole of NUL bytes exactly
	// as long as the output that was cleared.
	logf, err := os.OpenFile(s.logPath(name), os.O_WRONLY|os.O_CREATE|os.O_TRUNC|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}

	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = env
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Stdout = logf
	cmd.Stderr = logf
	// Own process group so Stop can signal the whole tree (npm -> node).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		logf.Close()
		return fmt.Errorf("start %q in %s: %w", command, dir, err)
	}

	p := &proc{cmd: cmd, done: make(chan struct{})}
	s.mu.Lock()
	s.procs[id] = p
	s.mu.Unlock()

	// Reap the process and drop it from the map when it exits on its own.
	go func() {
		cmd.Wait()
		logf.Close()
		s.mu.Lock()
		if s.procs[id] == p {
			delete(s.procs, id)
		}
		s.mu.Unlock()
		close(p.done)
	}()
	return nil
}

// Stop terminates app id's process group (SIGTERM, then SIGKILL after a grace
// period) and waits for it to be reaped. It is a no-op if nothing is running.
func (s *Supervisor) Stop(id int64) error {
	s.mu.Lock()
	p := s.procs[id]
	s.mu.Unlock()
	if p == nil || p.cmd.Process == nil {
		return nil
	}
	pgid := p.cmd.Process.Pid // group leader's pid == pgid (Setpgid)
	syscall.Kill(-pgid, syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(stopGrace):
		syscall.Kill(-pgid, syscall.SIGKILL)
		<-p.done
	}
	// The leader is reaped, but the rest of its group may not be: with
	// `sh -c "./run.sh"` the leader is the shell, and the server it started is
	// still exiting — holding the app's port — when the shell is gone. Wait for
	// the whole group, or a restart's port check finds the old server there.
	if !groupGone(pgid, stopGrace) {
		syscall.Kill(-pgid, syscall.SIGKILL)
		groupGone(pgid, time.Second)
	}
	return nil
}

// groupGone polls until no process is left in group pgid, up to wait.
func groupGone(pgid int, wait time.Duration) bool {
	for end := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
		// Only ESRCH means empty: a group of exiting processes answers EPERM on macOS.
		if syscall.Kill(-pgid, 0) == syscall.ESRCH {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

// PIDs returns the process-group leader pid of each live supervised app, keyed
// by app id — used by the metrics collector to sample host-process CPU/memory
// (containers are sampled separately via the engine).
func (s *Supervisor) PIDs() map[int64]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[int64]int, len(s.procs))
	for id, p := range s.procs {
		if p != nil && p.cmd != nil && p.cmd.Process != nil {
			if syscall.Kill(-p.cmd.Process.Pid, 0) == nil {
				out[id] = p.cmd.Process.Pid
			}
		}
	}
	return out
}

// Running reports whether app id has a live supervised process.
func (s *Supervisor) Running(id int64) bool {
	s.mu.Lock()
	p := s.procs[id]
	s.mu.Unlock()
	if p == nil || p.cmd.Process == nil {
		return false
	}
	// Signal 0 probes liveness without affecting the process.
	return syscall.Kill(-p.cmd.Process.Pid, 0) == nil
}

// RunBuild runs a one-shot build command synchronously and returns its combined
// output. Used for serve-mode static apps (and any pre-start build step).
func (s *Supervisor) RunBuild(dir, command string, env []string) (string, error) {
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = env
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("build %q failed: %w\n%s", command, err, string(out))
	}
	return string(out), nil
}

// Logs returns the last `tail` lines of an app's log file ("" if none yet).
func (s *Supervisor) Logs(name string, tail int) (string, error) {
	b, err := os.ReadFile(s.logPath(name))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	return strings.Join(lines, "\n"), nil
}

// ClearLogs empties an app's log file, and is safe while the app is running —
// see the O_APPEND note in Start. A log that was never written is already
// clear, so a missing file is success rather than an error.
func (s *Supervisor) ClearLogs(name string) error {
	if err := os.Truncate(s.logPath(name), 0); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// StopAll terminates every supervised process (used on xdev shutdown).
func (s *Supervisor) StopAll() {
	s.mu.Lock()
	ids := make([]int64, 0, len(s.procs))
	for id := range s.procs {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.Stop(id)
	}
}

func (s *Supervisor) logPath(name string) string {
	return filepath.Join(s.runDir, name+".log")
}
