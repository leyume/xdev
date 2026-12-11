package runtime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// Logs returns the last `tail` lines of the stack's combined container logs.
func Logs(ctx context.Context, engine Engine, workdir, project, file string, tail int) (string, error) {
	return Compose(ctx, engine, workdir, project, file,
		"logs", "--no-color", "--tail", strconv.Itoa(tail))
}

// Compose runs `<engine> compose -p <project> -f <file> <args...>` with its
// working directory set to workdir (so relative bind-mount paths in the compose
// file resolve correctly). It returns combined stdout+stderr either way; on
// failure the output is wrapped into the error for surfacing in the UI.
func Compose(ctx context.Context, engine Engine, workdir, project, file string, args ...string) (string, error) {
	full := append([]string{"compose", "-p", project, "-f", file}, args...)
	cmd := exec.CommandContext(ctx, string(engine), full...)
	cmd.Dir = workdir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s compose %s failed: %w%s\n%s",
			engine, strings.Join(args, " "), err, salient(string(out)), string(out))
	}
	return string(out), nil
}

// salient picks the one line of engine output worth putting on the error's
// first line — the UI flashes only that line, and "exit status 1" alone tells
// nobody anything. Prefers the last line that looks like an error report and
// falls back to the last non-empty line; returns "" (no suffix) for empty
// output. The full output still follows on the lines after.
func salient(out string) string {
	var last, errLine string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "\r"))
		if line == "" {
			continue
		}
		// podman's own wrapper around an external compose provider: always the
		// last line, always just "exit status 1". The provider's real error is
		// above it, so this one must not win.
		if strings.HasPrefix(line, "Error: executing ") {
			continue
		}
		last = line
		if low := strings.ToLower(line); strings.Contains(low, "error") ||
			strings.Contains(low, "failed") || strings.Contains(low, "cannot") {
			errLine = line
		}
	}
	if errLine != "" {
		last = errLine
	}
	if last == "" {
		return ""
	}
	const max = 400 // keep it flash-message sized
	if len(last) > max {
		last = last[:max] + "…"
	}
	return ": " + last
}

// Up brings the stack up in the background (detached), first creating any of
// the external networks it joins that are missing. Those are made once, when
// the project is, and the engine can lose them later — a recreated podman
// machine, a `network prune` — after which every `up` fails with "external
// network does not exist" until someone recreates it by hand.
func Up(ctx context.Context, engine Engine, workdir, project, file string, networks ...string) (string, error) {
	for _, n := range networks {
		if n == "" {
			continue
		}
		if err := NetworkCreate(ctx, engine, n); err != nil {
			return "", err
		}
	}
	return Compose(ctx, engine, workdir, project, file, "up", "-d")
}

// Down stops and removes the stack's containers and default network.
func Down(ctx context.Context, engine Engine, workdir, project, file string) (string, error) {
	return Compose(ctx, engine, workdir, project, file, "down")
}

// Stop stops containers but leaves them around for a quick start.
func Stop(ctx context.Context, engine Engine, workdir, project, file string) (string, error) {
	return Compose(ctx, engine, workdir, project, file, "stop")
}

// Running reports whether the stack has at least one running container. Used to
// reconcile the stored status with reality.
func Running(ctx context.Context, engine Engine, workdir, project, file string) bool {
	out, err := Compose(ctx, engine, workdir, project, file, "ps", "--status=running", "--quiet")
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) != ""
}

// Exec runs a bare `<engine> <args...>` command (not compose) and returns its
// combined output; on failure the output is wrapped into the error.
func Exec(ctx context.Context, engine Engine, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, string(engine), args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s failed: %w%s\n%s",
			engine, strings.Join(args, " "), err, salient(string(out)), string(out))
	}
	return string(out), nil
}

// ExecToFile runs `<engine> <args...>` streaming stdout to path (e.g. a
// mariadb-dump); stderr is captured and wrapped into the error on failure.
func ExecToFile(ctx context.Context, engine Engine, path string, args ...string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, string(engine), args...)
	cmd.Stdout = f
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		os.Remove(path) // don't leave a truncated file behind
		return fmt.Errorf("%s %s failed: %w\n%s",
			engine, strings.Join(args, " "), err, stderr.String())
	}
	return nil
}

// ExecInput runs `<engine> <args...>` with stdin read from path (e.g. a SQL
// dump fed to a mariadb client); output is wrapped into the error on failure.
func ExecInput(ctx context.Context, engine Engine, path string, args ...string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	cmd := exec.CommandContext(ctx, string(engine), args...)
	cmd.Stdin = f
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s failed: %w%s\n%s",
			engine, strings.Join(args, " "), err, salient(string(out)), string(out))
	}
	return string(out), nil
}

// NetworkCreate creates a named network if it doesn't already exist. Both
// podman and docker error with an "already exists" message we treat as success,
// keeping the call idempotent across engines.
func NetworkCreate(ctx context.Context, engine Engine, name string) error {
	out, err := exec.CommandContext(ctx, string(engine), "network", "create", name).CombinedOutput()
	if err == nil {
		return nil
	}
	if strings.Contains(strings.ToLower(string(out)), "already") {
		return nil
	}
	return fmt.Errorf("%s network create %s: %w\n%s", engine, name, err, string(out))
}

// NetworkRemove deletes a network, ignoring "not found".
func NetworkRemove(ctx context.Context, engine Engine, name string) error {
	out, err := exec.CommandContext(ctx, string(engine), "network", "rm", name).CombinedOutput()
	if err == nil {
		return nil
	}
	low := strings.ToLower(string(out))
	if strings.Contains(low, "not found") || strings.Contains(low, "no such") {
		return nil
	}
	return fmt.Errorf("%s network rm %s: %w\n%s", engine, name, err, string(out))
}
