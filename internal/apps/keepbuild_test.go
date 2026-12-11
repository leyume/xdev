package apps

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"xdev/internal/store"
)

func writeTree(t *testing.T, root string, files ...string) {
	t.Helper()
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func listTree(t *testing.T, root string) []string {
	t.Helper()
	var got []string
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			got = append(got, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(got)
	return got
}

func TestPruneToBuild(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, ".git/HEAD", ".env", ".env.production", ".env.production.example", ".envrc",
		"package.json", "src/main.ts", "src/.env.local", "node_modules/a/index.js",
		"dist/index.html", "dist/assets/app.js", ".github/workflows/ci.yml")
	if err := pruneToBuild(dir, "dist/"); err != nil {
		t.Fatal(err)
	}
	// Every dotenv file stays: the build reads .env.production, and git ignores
	// it, so nothing could bring it back (bpm-ui lost its VITE_API this way).
	want := []string{".env", ".env.production", ".env.production.example", ".git/HEAD",
		"dist/assets/app.js", "dist/index.html"}
	if got := listTree(t, dir); !equalStrings(got, want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
}

func TestPruneToBuildMonorepo(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, ".git/HEAD", "README.md", "apps/api/main.go", "apps/api/.env", "apps/web/src/a.ts",
		"apps/web/.env.production", "apps/web/dist/index.html", "packages/ui/x.ts")
	if err := pruneToBuild(dir, "apps/web/dist"); err != nil {
		t.Fatal(err)
	}
	want := []string{".git/HEAD", "apps/web/.env.production", "apps/web/dist/index.html"}
	if got := listTree(t, dir); !equalStrings(got, want) {
		t.Fatalf("kept %v, want %v", got, want)
	}
}

// A build that left no output must not cost the app its sources too.
func TestPruneToBuildRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		files []string
		root  string
	}{
		"missing output": {[]string{"src/a.ts"}, "dist"},
		"empty output":   {[]string{"src/a.ts"}, "dist"},
		"outside":        {[]string{"src/a.ts"}, "../x"},
		"app root":       {[]string{"src/a.ts"}, "."},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeTree(t, dir, tc.files...)
			if name == "empty output" {
				os.Mkdir(filepath.Join(dir, "dist"), 0o755)
			}
			if err := pruneToBuild(dir, tc.root); err == nil {
				t.Fatal("pruned; want a refusal")
			}
			if _, err := os.Stat(filepath.Join(dir, "src/a.ts")); err != nil {
				t.Fatalf("source deleted after a refusal: %v", err)
			}
		})
	}
}

func TestPruneToBuildSymlinkedOutput(t *testing.T) {
	dir, elsewhere := t.TempDir(), t.TempDir()
	writeTree(t, elsewhere, "index.html")
	writeTree(t, dir, "src/a.ts")
	if err := os.Symlink(elsewhere, filepath.Join(dir, "dist")); err != nil {
		t.Skip(err)
	}
	if err := pruneToBuild(dir, "dist"); err == nil {
		t.Fatal("pruned through a symlink; want a refusal")
	}
	if _, err := os.Stat(filepath.Join(dir, "src/a.ts")); err != nil {
		t.Fatalf("source deleted: %v", err)
	}
}

func TestKeepsOnlyBuild(t *testing.T) {
	base := store.App{KeepOnlyBuild: true, GitURL: "https://github.com/o/r", ServeMode: store.ServeStatic, RootDir: "dist"}
	if !keepsOnlyBuild(base) {
		t.Fatal("want pruning for a git app serving dist")
	}
	for name, mut := range map[string]func(*store.App){
		"off":         func(a *store.App) { a.KeepOnlyBuild = false },
		"not git":     func(a *store.App) { a.GitURL = "" },
		"own folder":  func(a *store.App) { a.SourceDir = "/home/me/site" },
		"command":     func(a *store.App) { a.ServeMode = store.ServeCommand },
		"no root dir": func(a *store.App) { a.RootDir = " " },
	} {
		a := base
		mut(&a)
		if keepsOnlyBuild(a) {
			t.Errorf("%s: pruning on, want off", name)
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The round trip a pruned app makes on every rebuild: prune, then get the
// sources back from git with the build output still in place.
func TestRestoreSourcesAfterPrune(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	writeTree(t, dir, "package.json", "src/main.ts", ".gitignore")
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("dist/\nnode_modules/\n"), 0o644)
	for _, args := range [][]string{{"init", "-q"}, {"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	writeTree(t, dir, "node_modules/a/index.js", "dist/index.html")
	app := store.App{KeepOnlyBuild: true, GitURL: "https://github.com/o/r", ServeMode: store.ServeStatic, RootDir: "dist"}
	if msg := pruneAfterBuild(app, dir); !strings.Contains(msg, "kept only dist/") {
		t.Fatalf("prune: %q", msg)
	}
	if err := restoreSources(app, dir); err != nil {
		t.Fatal(err)
	}
	got := listTree(t, dir)
	for _, f := range []string{"package.json", "src/main.ts", ".gitignore", "dist/index.html"} {
		found := false
		for _, g := range got {
			found = found || g == f
		}
		if !found {
			t.Errorf("%s missing after restore: %v", f, got)
		}
	}
	for _, g := range got {
		if strings.HasPrefix(g, "node_modules/") {
			t.Errorf("node_modules came back: %v", got)
		}
	}
}
