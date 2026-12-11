package apps

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"xdev/internal/store"
)

const switchCompose = `services:
  app:
    environment:
      DB_HOST: db
      DB_DATABASE: laravel
      DB_PASSWORD: secret
    networks:
      - internal
      - projectnet

  db:
    environment:
      MYSQL_ROOT_PASSWORD: rootpw
      MYSQL_DATABASE: laravel
      MYSQL_USER: laravel
      MYSQL_PASSWORD: secret
    networks:
      - internal

networks:
  internal:
  projectnet:
    name: xdev_bpm
    external: true
`

// TestLaravelDBSwitchEdits: the pieces a switch is made of — reading the app's
// own database from compose, repointing the app service, joining xdev_shared
// once, and rewriting .env — without touching the db service.
func TestLaravelDBSwitchEdits(t *testing.T) {
	own := dedicatedConn(switchCompose)
	if own.Name != "laravel" || own.User != "laravel" || own.Pass != "secret" || own.RootPass != "rootpw" {
		t.Fatalf("dedicatedConn = %+v", own)
	}
	to := dbConn{Host: "xdev-db", Port: "3306", Name: "bpm_api", User: "bpm_api", Pass: "abc"}
	y := switchCompose
	for _, kv := range to.pairs(false) {
		y = setComposeKeys(y, []string{kv[0]}, kv[1])
	}
	y, err := joinSharedNetwork(y)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := joinSharedNetwork(y); again != y {
		t.Error("joining twice changed the file")
	}
	for _, want := range []string{`DB_HOST: "xdev-db"`, `DB_DATABASE: "bpm_api"`, "      - projectnet\n      - shareddb\n",
		"name: xdev_shared", "MYSQL_DATABASE: laravel", "MYSQL_PASSWORD: secret"} {
		if !strings.Contains(y, want) {
			t.Errorf("missing %q\n%s", want, y)
		}
	}
	if dedicatedConn(y).Name != "laravel" {
		t.Error("the app's own database settings were lost — switching back would be impossible")
	}

	env := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(env, []byte("APP_KEY=k\nDB_HOST=db\n"), 0o600)
	if err := setEnvKeys(env, to.pairs(false)); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(env)
	if !strings.Contains(string(b), "APP_KEY=k\nDB_HOST=xdev-db\n") || !strings.Contains(string(b), "DB_DATABASE=bpm_api\n") {
		t.Errorf(".env = %q", b)
	}
	if !strings.Contains(to.envBlock(), "DATABASE_URL=mysql://bpm_api:abc@xdev-db:3306/bpm_api") {
		t.Errorf("envBlock = %q", to.envBlock())
	}
}

// TestExternalAndChoices: an external URL becomes Laravel's settings with the
// URL kept verbatim; the form's one value maps to a target.
func TestExternalAndChoices(t *testing.T) {
	c, err := parseExternalDB("postgres://u:p%40ss@db.example.com/app")
	if err != nil || c.Driver != "pgsql" || c.Port != "5432" || c.Pass != "p@ss" || c.Name != "app" {
		t.Fatalf("postgres = %+v (%v)", c, err)
	}
	if got := c.pairs(true)[6][1]; got != "postgres://u:p%40ss@db.example.com/app" {
		t.Errorf("DATABASE_URL = %q, want the URL as given", got)
	}
	for _, bad := range []string{"db.example.com", "mysql://db.example.com/app", "redis://u:p@h/0", "mysql://u:p@h"} {
		if _, err := parseExternalDB(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if got := ParseDBChoice("app:11", ""); got.Mode != "shared" || got.From != 11 {
		t.Errorf("app:11 = %+v", got)
	}
	if got := ParseDBChoice("external", "mysql://u:p@h/d"); got.Mode != "external" || got.URL == "" {
		t.Errorf("external = %+v", got)
	}
	if got := ParseDBChoice("", ""); got.Mode != "" {
		t.Errorf("none = %+v", got)
	}
}

// TestAddDedicatedService: a binary switched to its own MariaDB gets the db
// service, the private network on the app service, and its declaration; and
// dedicatedConn can then read it back (which is how switching back finds it).
func TestAddDedicatedService(t *testing.T) {
	base := "services:\n  app:\n    networks:\n      - projectnet\n\nnetworks:\n  projectnet:\n    name: xdev_bpm\n    external: true\n"
	y, err := addDedicatedService(base, "bpm", "api2", dbConn{Name: "app", User: "app", Pass: "pw"}, "root")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"      - projectnet\n      - internal\n", "  db:\n", "container_name: bpm_api2_db",
		"\nnetworks:\n  projectnet:", "  internal:\n"} {
		if !strings.Contains(y, want) {
			t.Errorf("missing %q\n%s", want, y)
		}
	}
	if strings.Count(y, "\nnetworks:") != 1 {
		t.Errorf("top-level networks duplicated\n%s", y)
	}
	if d := dedicatedConn(y); d.Name != "app" || d.Pass != "pw" || d.RootPass != "root" {
		t.Errorf("read back %+v", d)
	}

	env := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(env, []byte("APP_URL=x\nDB_HOST=h\nDATABASE_URL=u\n"), 0o600)
	clearEnvKeys(env, dbKeys)
	if b, _ := os.ReadFile(env); string(b) != "APP_URL=x\n" {
		t.Errorf("after clearing: %q", b)
	}
}

// TestSwitchGuards: the refusals that protect data, all of which must happen
// before anything is provisioned, copied or rewritten — so they run here with
// no container engine at all.
func TestSwitchGuards(t *testing.T) {
	svc, st, proj := editFixture(t)
	owner, err := st.CreateApp(store.App{ProjectID: proj.ID, Name: "api", Slug: "api", Type: store.TypeBinary,
		ServeMode: store.ServeContainer, DBMode: store.DBShared})
	if err != nil {
		t.Fatal(err)
	}
	guest, _ := st.CreateApp(store.App{ProjectID: proj.ID, Name: "api2", Slug: "api2", Type: store.TypeBinary,
		ServeMode: store.ServeContainer, DBMode: store.DBShared, DBName: SharedDBName(proj.Slug, "api")})
	direct, _ := st.CreateApp(store.App{ProjectID: proj.ID, Name: "cli", Slug: "cli", Type: store.TypeBinary,
		ServeMode: store.ServeCommand})

	for _, c := range []struct {
		name string
		id   int64
		t    DBTarget
		copy bool
		want string
	}{
		{"owner leaves while a guest reads it", owner.ID, DBTarget{}, false, "api2 also uses"},
		{"owner to external while a guest reads it", owner.ID, DBTarget{Mode: store.DBExternal, URL: "mysql://u:p@h/d"}, false, "api2 also uses"},
		{"copy into another app's database", guest.ID, DBTarget{Mode: store.DBShared, From: owner.ID}, true, "overwrite another app's"},
		{"copy into an external database", guest.ID, DBTarget{Mode: store.DBExternal, URL: "mysql://u:p@h/d"}, true, "external database"},
		{"dedicated for a host process", direct.ID, DBTarget{Mode: store.DBDedicated}, false, "runs in a container"},
	} {
		err := svc.SetAppDB(c.id, c.t, c.copy)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	if a, _ := st.AppByID(owner.ID); a.DBMode != store.DBShared {
		t.Errorf("a refused switch changed the owner to %q", a.DBMode)
	}
}
