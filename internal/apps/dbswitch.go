package apps

// Which database an app uses, at create and afterwards: none, the shared xdev
// MariaDB (a database of its own there, or another app's), a MariaDB in its own
// stack, or an external server given as a URL.
//
// A switch only repoints the app. The database it leaves keeps running and
// keeps its data — a laravel app's db service, a shared database, a binary's
// own db service — which is what makes every switch reversible. "Copy the data
// across" is the one step that writes to a database, and it only ever writes
// to one the switching app owns.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"xdev/internal/runtime"
	"xdev/internal/store"
)

// copyTimeout bounds a dump + import; a dev database takes seconds, a big one
// minutes.
const copyTimeout = 15 * time.Minute

// dbConn is where an app connects and as whom. Driver is Laravel's
// DB_CONNECTION; URL, when set, is kept verbatim as DATABASE_URL.
type dbConn struct {
	Driver, Host, Port, Name, User, Pass, URL string
}

// pairs are the settings an app reads its database from. A switch rewrites
// them in the compose environment (laravel) and the app's .env alike.
func (c dbConn) pairs(withURL bool) [][2]string {
	driver := c.Driver
	if driver == "" {
		driver = "mysql"
	}
	p := [][2]string{{"DB_CONNECTION", driver}, {"DB_HOST", c.Host}, {"DB_PORT", c.Port},
		{"DB_DATABASE", c.Name}, {"DB_USERNAME", c.User}, {"DB_PASSWORD", c.Pass}}
	if withURL {
		p = append(p, [2]string{"DATABASE_URL", c.url()})
	}
	return p
}

// url is DATABASE_URL: the one the user gave, or built from the parts
// (generated passwords are hex, so they need no escaping).
func (c dbConn) url() string {
	if c.URL != "" {
		return c.URL
	}
	return fmt.Sprintf("mysql://%s:%s@%s:%s/%s", c.User, c.Pass, c.Host, c.Port, c.Name)
}

// envBlock is the .env a binary app gets at create: Laravel's names, plus
// DATABASE_URL for anything that takes one string (sqlx, Laravel Rust).
func (c dbConn) envBlock() string {
	var b strings.Builder
	b.WriteString("# Database — written by xdev (Settings → Database changes it).\n")
	for _, kv := range c.pairs(true) {
		b.WriteString(kv[0] + "=" + kv[1] + "\n")
	}
	return b.String()
}

// dbKeys are every setting pairs can write, for clearing them.
var dbKeys = []string{"DB_CONNECTION", "DB_HOST", "DB_PORT", "DB_DATABASE", "DB_USERNAME", "DB_PASSWORD", "DATABASE_URL"}

// parseExternalDB reads a connection URL — mysql://, mariadb://, postgres:// —
// into the parts the app's settings need. Only the scheme picks the driver.
func parseExternalDB(raw string) (dbConn, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User == nil {
		return dbConn{}, errors.New("give the database as a URL: mysql://user:password@host:3306/database")
	}
	c := dbConn{URL: strings.TrimSpace(raw), Host: u.Hostname(), Port: u.Port(),
		Name: strings.TrimPrefix(u.Path, "/"), User: u.User.Username()}
	c.Pass, _ = u.User.Password()
	switch u.Scheme {
	case "mysql", "mariadb":
		c.Driver, c.Port = "mysql", or(c.Port, "3306")
	case "postgres", "postgresql", "pgsql":
		c.Driver, c.Port = "pgsql", or(c.Port, "5432")
	default:
		return dbConn{}, fmt.Errorf("unsupported database type %q — use mysql://, mariadb:// or postgres://", u.Scheme)
	}
	if c.Name == "" || strings.Contains(c.Name, "/") {
		return dbConn{}, errors.New("the URL needs the database name as its path: …@host:3306/database")
	}
	return c, nil
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// DBTarget is where an app should connect. Mode is "" (none), "shared",
// "dedicated" (its own MariaDB) or "external"; From picks another app's shared
// database; URL is the external server.
type DBTarget struct {
	Mode string
	From int64
	URL  string
}

// ParseDBChoice reads the form's single database value: "", shared, app:<id>,
// dedicated, external.
func ParseDBChoice(v, extURL string) DBTarget {
	if id, ok := strings.CutPrefix(v, "app:"); ok {
		var n int64
		fmt.Sscan(id, &n)
		return DBTarget{Mode: store.DBShared, From: n}
	}
	switch v {
	case store.DBShared, store.DBDedicated:
		return DBTarget{Mode: v}
	case store.DBExternal:
		return DBTarget{Mode: v, URL: extURL}
	}
	return DBTarget{}
}

// DBChoice is the app's current database as the form's value.
func (s *Service) DBChoice(app store.App) string {
	switch app.DBMode {
	case store.DBExternal, store.DBDedicated:
		return app.DBMode
	case store.DBShared:
		if app.DBName == "" {
			return store.DBShared
		}
		if proj, err := s.store.ProjectByID(app.ProjectID); err == nil {
			apps, _ := s.store.ListAppsByProject(proj.ID)
			for _, a := range apps {
				if a.ID != app.ID && SharedDBName(proj.Slug, a.Slug) == app.DBName {
					return fmt.Sprintf("app:%d", a.ID)
				}
			}
		}
		return store.DBShared
	}
	if app.Type == "laravel" {
		return store.DBDedicated // a laravel app's own MariaDB is its "" mode
	}
	return ""
}

// CanSwitchDB reports whether an app's database can be changed here: any
// binary app, and a laravel stack xdev generated that still has its own db
// service (one created in shared mode never had one to fall back on).
func (s *Service) CanSwitchDB(app store.App) bool {
	if app.Type == store.TypeBinary {
		return true
	}
	if app.Type != "laravel" || app.ComposePath == "" {
		return false
	}
	b, err := os.ReadFile(app.ComposePath)
	return err == nil && dedicatedConn(string(b)).Name != ""
}

// SetAppDB points an app at a database, copying the current one's data into
// it first when copyData. A running app is restarted onto it.
func (s *Service) SetAppDB(id int64, t DBTarget, copyData bool) error {
	app, err := s.store.AppByID(id)
	if err != nil {
		return err
	}
	if !s.CanSwitchDB(app) {
		return errors.New("this app's database can't be switched here")
	}
	laravel := app.Type == "laravel"
	switch {
	case laravel && t.Mode == "":
		return errors.New("a laravel app needs a database")
	case t.Mode == store.DBDedicated && app.IsHostProc():
		return errors.New("a dedicated database runs in a container — run the app in a container, or pick a shared or external database")
	case copyData && t.Mode == store.DBExternal:
		return errors.New("xdev doesn't write to an external database — switch without copying, and load the data there yourself")
	case copyData && t.From != 0:
		return errors.New("copying would overwrite another app's database — switch without copying to use its data as it is")
	}
	proj, err := s.store.ProjectByID(app.ProjectID)
	if err != nil {
		return err
	}
	own := SharedDBName(proj.Slug, app.Slug)
	ctx, cancel := context.WithTimeout(context.Background(), copyTimeout)
	defer cancel()
	engine := s.dedicatedEngine(app)

	// Leaving our own shared database while another app reads it would leave
	// that app on data nobody writes any more.
	if app.DBMode == store.DBShared && app.DBName == "" && !(t.Mode == store.DBShared && t.From == 0) {
		if guests, _ := s.store.SharedDBGuests(own); len(guests) > 0 {
			return fmt.Errorf("%s also uses this app's shared database — point it elsewhere first", guests[0].Name)
		}
	}

	var yaml string
	if app.ComposePath != "" {
		b, err := os.ReadFile(app.ComposePath)
		if err != nil {
			return err
		}
		yaml = string(b)
	}
	from, hasFrom := s.dbEndOf(ctx, engine, app, proj, yaml)

	// ---- where to: provision it, and work out how the app reaches it ----
	var to dbConn
	dbName := ""
	switch t.Mode {
	case store.DBShared:
		next := app
		if to, err = s.sharedConn(ctx, &next, proj, t.From); err != nil {
			return err
		}
		dbName = next.DBName
		if app.ComposePath != "" {
			if yaml, err = joinSharedNetwork(yaml); err != nil {
				return err
			}
		}
	case store.DBDedicated:
		if d := dedicatedConn(yaml); d.Name != "" {
			to = d.dbConn // laravel's own, or a binary switching back: the service and its data are still there
		} else {
			to = dbConn{Host: "db", Port: "3306", Name: "app", User: "app", Pass: randHex(16)}
			if yaml, err = addDedicatedService(yaml, proj.Slug, app.Slug, to, randHex(16)); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Join(s.appDir(app), "_volumes", "mysql"), 0o755); err != nil {
				return err
			}
		}
	case store.DBExternal:
		if to, err = parseExternalDB(t.URL); err != nil {
			return err
		}
	}

	// ---- copy, before anything about the app changes ----
	if copyData && t.Mode != "" {
		if !hasFrom {
			return errors.New("there is no current database of xdev's to copy from (or it isn't running — start the app)")
		}
		if yaml != "" {
			if err := writeComposeEdit(app.ComposePath, yaml); err != nil { // the db service must exist to receive it
				return err
			}
		}
		dst, err := s.targetEnd(ctx, engine, app, proj, to, t.Mode)
		if err != nil {
			return err
		}
		if err := s.copyDB(ctx, engine, from, dst); err != nil {
			return fmt.Errorf("copy the data: %w", err)
		}
	}

	// ---- repoint the app ----
	if laravel {
		for _, kv := range to.pairs(false) {
			yaml = setComposeKeys(yaml, []string{kv[0]}, kv[1])
		}
	}
	if yaml != "" {
		if err := writeComposeEdit(app.ComposePath, yaml); err != nil {
			return err
		}
	}
	if envFile, err := s.envPath(app.ID); err == nil {
		if t.Mode == "" {
			err = clearEnvKeys(envFile, dbKeys)
		} else if exists(envFile) || !laravel {
			err = setEnvKeys(envFile, to.pairs(!laravel))
		}
		if err != nil {
			return err
		}
	}
	// A guest's user on the other app's database goes once it stops being one.
	if app.DBName != "" && dbName != app.DBName {
		if rootPass, _ := s.store.GetSetting(sharedDBRootKey); rootPass != "" {
			s.sharedSQL(ctx, engine, rootPass, fmt.Sprintf("DROP USER IF EXISTS '%s'@'%%';", own))
		}
	}
	mode := t.Mode
	if laravel && mode == store.DBDedicated {
		mode = "" // laravel's own MariaDB has always been ""
	}
	if err := s.store.SetDB(app.ID, mode, dbName); err != nil {
		return err
	}
	if app.Status != store.AppRunning {
		return nil
	}
	if app.IsHostProc() {
		fresh, err := s.store.AppByID(app.ID)
		if err != nil {
			return err
		}
		return s.startStatic(fresh)
	}
	if _, eng, workdir, pname, file, err := s.composeCtx(app.ID); err == nil {
		runtime.Down(ctx, eng, workdir, pname, file)
	}
	return s.Start(app.ID)
}

// sharedConn provisions the app's place on the shared server — a database of
// its own, or a user of its own on another app's (recorded in app.DBName) —
// and says how the app reaches it: xdev-db from a container, the published
// loopback port from the host.
func (s *Service) sharedConn(ctx context.Context, app *store.App, proj store.Project, from int64) (dbConn, error) {
	engine := s.dedicatedEngine(*app)
	own := SharedDBName(proj.Slug, app.Slug)
	conn := dbConn{Host: sharedDBContainer, Port: "3306", Name: own, User: own}
	if app.IsHostProc() {
		port, err := s.sharedDBHostPort(ctx, engine, app.Port)
		if err != nil {
			return conn, err
		}
		conn.Host, conn.Port = "127.0.0.1", fmt.Sprint(port)
	}
	var err error
	app.DBName = ""
	if from == 0 {
		conn.Pass, err = s.provisionSharedDB(ctx, engine, own)
		return conn, err
	}
	other, oerr := s.store.AppByID(from)
	if oerr != nil || other.ProjectID != proj.ID || other.ID == app.ID || other.DBMode != store.DBShared {
		return conn, errors.New("that app has no database on the shared server to use")
	}
	conn.Name = other.DBName
	if conn.Name == "" {
		conn.Name = SharedDBName(proj.Slug, other.Slug)
	}
	conn.Pass, err = s.provisionSharedGuest(ctx, engine, conn.Name, own)
	app.DBName = conn.Name
	return conn, err
}

// dbEndOf is the app's current database as a copy source, when it is one xdev
// runs: its own or another app's database on xdev-db, or its db service.
func (s *Service) dbEndOf(ctx context.Context, engine runtime.Engine, app store.App, proj store.Project, yaml string) (dbEnd, bool) {
	switch {
	case app.DBMode == store.DBShared:
		rootPass, _ := s.store.GetSetting(sharedDBRootKey)
		name := app.DBName
		if name == "" {
			name = SharedDBName(proj.Slug, app.Slug)
		}
		return dbEnd{sharedDBContainer, rootPass, name}, true
	case app.DBMode == store.DBDedicated || (app.Type == "laravel" && app.DBMode == ""):
		d := dedicatedConn(yaml)
		c := proj.Slug + "_" + app.Slug + "_db"
		return dbEnd{c, d.RootPass, d.Name}, d.Name != "" && containerRunning(ctx, engine, c)
	}
	return dbEnd{}, false
}

// targetEnd is the database a copy writes to, brought up if it is a db
// service that is not running yet.
func (s *Service) targetEnd(ctx context.Context, engine runtime.Engine, app store.App, proj store.Project, to dbConn, mode string) (dbEnd, error) {
	if mode == store.DBShared {
		rootPass, err := s.ensureSharedDB(ctx, engine)
		return dbEnd{sharedDBContainer, rootPass, to.Name}, err
	}
	b, err := os.ReadFile(app.ComposePath)
	if err != nil {
		return dbEnd{}, err
	}
	end := dbEnd{proj.Slug + "_" + app.Slug + "_db", dedicatedConn(string(b)).RootPass, to.Name}
	if !containerRunning(ctx, engine, end.container) {
		_, eng, workdir, pname, file, err := s.composeCtx(app.ID)
		if err != nil {
			return end, err
		}
		if _, err := runtime.Compose(ctx, eng, workdir, pname, file, "up", "-d", "db"); err != nil {
			return end, err
		}
	}
	return end, waitDB(ctx, engine, end)
}

// waitDB polls until a freshly started MariaDB answers.
func waitDB(ctx context.Context, engine runtime.Engine, end dbEnd) error {
	deadline := time.Now().Add(90 * time.Second)
	for {
		args, err := clientArgs(ctx, engine, end, false)
		if err == nil {
			_, err = runtime.Exec(ctx, engine, append(args, "mariadb", "--skip-ssl", "-h"+end.container, "-uroot", "-e", "SELECT 1")...)
		}
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("%s did not become ready: %w", end.container, err)
		}
		time.Sleep(2 * time.Second)
	}
}

// dedicatedCreds is the db service's own settings, read from the compose file.
type dedicatedCreds struct {
	dbConn
	RootPass string
}

// dedicatedConn reads the app's own database from its compose file's db
// service (MYSQL_* or MARIADB_*). Name is "" when there is none.
func dedicatedConn(yaml string) dedicatedCreds {
	get := func(suffix string) string {
		for _, p := range []string{"MARIADB_", "MYSQL_"} {
			m := regexp.MustCompile(`(?m)^[ \t]+` + p + suffix + `:[ \t]*"?([^"\n]*?)"?[ \t]*$`).FindStringSubmatch(yaml)
			if m != nil {
				return m[1]
			}
		}
		return ""
	}
	return dedicatedCreds{
		dbConn:   dbConn{Host: "db", Port: "3306", Name: get("DATABASE"), User: get("USER"), Pass: get("PASSWORD")},
		RootPass: get("ROOT_PASSWORD"),
	}
}

// joinSharedNetwork puts a compose file's app service on xdev_shared.
// ponytail: string surgery on generated YAML; a file reshaped by hand past
// recognition is refused rather than guessed at.
func joinSharedNetwork(yaml string) (string, error) {
	if strings.Contains(yaml, "name: "+sharedDBNetwork) {
		return yaml, nil
	}
	return addNetwork(yaml, "shareddb", "  # The platform's shared MariaDB (xdev-db).\n  shareddb:\n    name: "+sharedDBNetwork+"\n    external: true\n")
}

// appNetLine is the app service's project-network entry — the first service
// on it in every xdev template.
const appNetLine = "      - projectnet\n"

// addNetwork puts the app service on network name and appends decl to the
// top-level networks block (the last block of every xdev template).
func addNetwork(yaml, name, decl string) (string, error) {
	if !strings.Contains(yaml, appNetLine) || !regexp.MustCompile(`(?m)^networks:\s*$`).MatchString(yaml) {
		return "", fmt.Errorf("can't find where to add the %s network in this compose file — add it to the app service by hand", name)
	}
	yaml = strings.Replace(yaml, appNetLine, appNetLine+"      - "+name+"\n", 1)
	return strings.TrimRight(yaml, "\n") + "\n" + decl, nil
}

// addDedicatedService gives a binary's stack its own MariaDB — the service
// the template writes for a binary created with one.
func addDedicatedService(yaml, projSlug, appSlug string, c dbConn, rootPass string) (string, error) {
	yaml, err := addNetwork(yaml, "internal", "  internal:\n")
	if err != nil {
		return "", err
	}
	svc := fmt.Sprintf(`

  # This app's own MariaDB, reached as db:3306; data under _volumes/mysql.
  db:
    image: %s
    container_name: %s_%s_db
    restart: unless-stopped
    environment:
      MARIADB_DATABASE: %s
      MARIADB_USER: %s
      MARIADB_PASSWORD: %s
      MARIADB_ROOT_PASSWORD: %s
    volumes:
      - ../_volumes/mysql:/var/lib/mysql
    networks:
      - internal

networks:`, sharedDBImage, projSlug, appSlug, c.Name, c.User, c.Pass, rootPass)
	return regexp.MustCompile(`\n*\nnetworks:[ \t]*\n`).ReplaceAllLiteralString(yaml, svc+"\n"), nil
}

// setEnvKeys sets KEY=value lines in a dotenv file (created if missing),
// appending any that are not there yet.
func setEnvKeys(path string, pairs [][2]string) error {
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	s := string(b)
	for _, kv := range pairs {
		re := regexp.MustCompile(`(?m)^` + kv[0] + `=.*$`)
		if re.MatchString(s) {
			s = re.ReplaceAllLiteralString(s, kv[0]+"="+kv[1])
		} else {
			s = strings.TrimRight(s, "\n") + "\n" + kv[0] + "=" + kv[1] + "\n"
		}
	}
	return os.WriteFile(path, []byte(strings.TrimLeft(s, "\n")), 0o600)
}

// clearEnvKeys removes KEY= lines from a dotenv file, if it exists.
func clearEnvKeys(path string, keys []string) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	re := regexp.MustCompile(`(?m)^(` + strings.Join(keys, "|") + `)=.*\n?`)
	return os.WriteFile(path, re.ReplaceAll(b, nil), 0o600)
}

// EnvDBConn reads the database an app's .env points at, for showing it.
func (s *Service) EnvDBConn(app store.App) (host, port, name, user string) {
	p, err := s.envPath(app.ID)
	if err != nil {
		return
	}
	host, _ = envValue(p, "DB_HOST")
	port, _ = envValue(p, "DB_PORT")
	name, _ = envValue(p, "DB_DATABASE")
	user, _ = envValue(p, "DB_USERNAME")
	return
}

// dbEnd is one side of a copy: a MariaDB container, its root password, and
// the database.
type dbEnd struct{ container, rootPass, db string }

// copyDB replaces dst's tables with src's. Both ends are reached by a
// throwaway mariadb:11 client on the container's own network, because the
// older dedicated images carry a server but no client tools.
func (s *Service) copyDB(ctx context.Context, engine runtime.Engine, src, dst dbEnd) error {
	if !validIdent(src.db) || !validIdent(dst.db) {
		return errors.New("unexpected database name")
	}
	if src == dst {
		return nil
	}
	tmp, err := os.MkdirTemp("", "xdev-dbcopy-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	dump := filepath.Join(tmp, "dump.sql")
	args, err := clientArgs(ctx, engine, src, false)
	if err != nil {
		return err
	}
	args = append(args, "mariadb-dump", "--skip-ssl", "-h"+src.container, "-uroot",
		"--single-transaction", "--routines", "--triggers", src.db)
	if err := runtime.ExecToFile(ctx, engine, dump, args...); err != nil {
		return err
	}
	// Start dst empty so a table that exists only there doesn't survive.
	reset := fmt.Sprintf("DROP DATABASE IF EXISTS `%[1]s`; CREATE DATABASE `%[1]s`;", dst.db)
	if args, err = clientArgs(ctx, engine, dst, false); err != nil {
		return err
	}
	if _, err := runtime.Exec(ctx, engine, append(args, "mariadb", "--skip-ssl", "-h"+dst.container, "-uroot", "-e", reset)...); err != nil {
		return err
	}
	if args, err = clientArgs(ctx, engine, dst, true); err != nil {
		return err
	}
	_, err = runtime.ExecInput(ctx, engine, dump, append(args, "mariadb", "--skip-ssl", "-h"+dst.container, "-uroot", dst.db)...)
	return err
}

// clientArgs is `run --rm [-i] --network <the container's> -e MYSQL_PWD=… mariadb:11`.
func clientArgs(ctx context.Context, engine runtime.Engine, end dbEnd, stdin bool) ([]string, error) {
	nets, err := runtime.Exec(ctx, engine, "inspect", end.container, "--format",
		`{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}`)
	if err != nil || strings.TrimSpace(nets) == "" {
		return nil, fmt.Errorf("no network to reach %s on", end.container)
	}
	args := []string{"run", "--rm"}
	if stdin {
		args = append(args, "-i")
	}
	return append(args, "--network", strings.Fields(nets)[0], "-e", "MYSQL_PWD="+end.rootPass, sharedDBImage), nil
}

// provisionSharedGuest gives user its own login on the shared server with full
// rights on another app's database db — sharing the data, not the password.
func (s *Service) provisionSharedGuest(ctx context.Context, engine runtime.Engine, db, user string) (string, error) {
	if !validIdent(db) || !validIdent(user) {
		return "", errors.New("unexpected database or user name")
	}
	rootPass, err := s.ensureSharedDB(ctx, engine)
	if err != nil {
		return "", err
	}
	pass := randHex(16)
	stmts := fmt.Sprintf("CREATE USER IF NOT EXISTS '%[1]s'@'%%' IDENTIFIED BY '%[2]s';"+
		" ALTER USER '%[1]s'@'%%' IDENTIFIED BY '%[2]s';"+
		" GRANT ALL PRIVILEGES ON `%[3]s`.* TO '%[1]s'@'%%'; FLUSH PRIVILEGES;", user, pass, db)
	if _, err := s.sharedSQL(ctx, engine, rootPass, stmts); err != nil {
		return "", err
	}
	return pass, nil
}

// binaryDB provisions the database a binary app is created with (shared or
// external — a dedicated one is the template's) and returns how it connects.
func (s *Service) binaryDB(app *store.App, opts *CreateOpts, proj store.Project) (dbConn, error) {
	if opts.DBMode == store.DBExternal {
		c, err := parseExternalDB(opts.DBURL)
		app.DBMode = store.DBExternal
		return c, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	c, err := s.sharedConn(ctx, app, proj, opts.DBFrom)
	app.DBMode = store.DBShared
	return c, err
}
