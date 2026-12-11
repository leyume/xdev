package apps

// Keeping only the build output. A git app that serves a folder (RootDir) can
// drop everything else in its checkout once a build has produced that folder:
// the sources, node_modules, the lot. .git stays so the next deploy can fetch,
// and every dotenv file (.env, .env.production, …) stays: the build reads them,
// a repository ignores them, so git could never bring one back — Vite would
// then bake "undefined" into the bundle for each VITE_* it no longer finds. Before any later build the
// sources come back from git (gitsrc.Restore, or the deploy's own reset), so a
// pruned app builds exactly like one that was never pruned — only slower, as
// its dependencies are installed from scratch each time.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"xdev/internal/gitsrc"
	"xdev/internal/store"
)

// keepsOnlyBuild reports whether app's checkout is pruned to its build output.
func keepsOnlyBuild(app store.App) bool {
	return app.KeepOnlyBuild && app.IsGit() && app.SourceDir == "" &&
		app.ServeMode == store.ServeStatic && strings.TrimSpace(app.RootDir) != ""
}

// restoreSources brings a pruned checkout's tracked files back before a build.
// A no-op for an app that is not pruned.
func restoreSources(app store.App, dir string) error {
	if !keepsOnlyBuild(app) || !gitsrc.IsRepo(dir) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), cloneTimeout)
	defer cancel()
	if err := gitsrc.Restore(ctx, dir); err != nil {
		return fmt.Errorf("restore the sources to build: %w", err)
	}
	return nil
}

// pruneToBuild deletes everything in dir except .git, dotenv files and the
// folder rootDir names (relative to dir; "apps/web/dist" keeps just that chain,
// and the dotenv files at each step of it, where a monorepo's build reads them). It
// refuses when the build left that folder missing or empty, so a build that
// failed quietly never costs the app its sources and its last output at once.
func pruneToBuild(dir, rootDir string) error {
	rel := path.Clean(strings.Trim(strings.TrimSpace(rootDir), "/"))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) {
		return fmt.Errorf("folder to serve %q is not inside the app folder", rootDir)
	}
	out := filepath.Join(dir, filepath.FromSlash(rel))
	if empty, err := isEmptyDir(out); err != nil {
		return fmt.Errorf("nothing pruned: the build output %s is missing: %w", rel, err)
	} else if empty {
		return fmt.Errorf("nothing pruned: the build output %s is empty", rel)
	}
	parts := strings.Split(rel, "/")
	cur := dir
	for i, keep := range parts {
		// Every step of the kept path must be a real directory: following a
		// symlink here could walk out of the app folder.
		next := filepath.Join(cur, keep)
		if st, err := os.Lstat(next); err != nil {
			return err
		} else if !st.IsDir() {
			return fmt.Errorf("nothing pruned: %s is not a plain directory", strings.Join(parts[:i+1], "/"))
		}
		entries, err := os.ReadDir(cur)
		if err != nil {
			return err
		}
		var errs []error
		for _, e := range entries {
			name := e.Name()
			if name == keep || (i == 0 && name == ".git") || (isDotenv(name) && e.Type().IsRegular()) {
				continue
			}
			if err := os.RemoveAll(filepath.Join(cur, name)); err != nil {
				errs = append(errs, err)
			}
		}
		if err := errors.Join(errs...); err != nil {
			return err
		}
		cur = next
	}
	return nil
}

// pruneAfterBuild prunes app's checkout when it keeps only its build output,
// and returns a line for the build log. A failure is reported, not returned:
// the build succeeded and its output is serving, so the deploy did too.
func pruneAfterBuild(app store.App, dir string) string {
	if !keepsOnlyBuild(app) {
		return ""
	}
	if err := pruneToBuild(dir, app.RootDir); err != nil {
		return "\nxdev: keep only the build output: " + err.Error() + "\n"
	}
	return "\nxdev: kept only " + strings.Trim(app.RootDir, "/") + "/ (plus .git and .env files)\n"
}

// isDotenv reports whether name is a dotenv file: .env or .env.<anything>
// (.env.production, .env.local, .env.production.example).
func isDotenv(name string) bool {
	return name == ".env" || strings.HasPrefix(name, ".env.")
}
