// Package apps implements app-level lifecycle: rendering an app's compose stack
// from a template, scaffolding starter content, allocating a host port, and
// driving start/stop/delete through the container runtime.
//
// Container apps (wordpress, laravel) generate the bizepp-style layout:
//
//	projects/<project>/<app>/_/compose.yml   (generated)
//	projects/<project>/<app>/app/            (bind-mounted content)
//
// Static apps run on the host (system Node, or file-served by Caddy) with no
// container, so their code lives directly in the app folder and their lifecycle
// goes through the hostproc supervisor instead of compose:
//
//	projects/<project>/<app>/                (your code, directly here)
package apps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime" // stdlib; xdev/internal/runtime owns the plain name here
	"strings"
	"time"

	"xdev/internal/gitsrc"
	"xdev/internal/hostproc"
	"xdev/internal/naming"
	"xdev/internal/runtime"
	"xdev/internal/secrets"
	"xdev/internal/store"
	"xdev/internal/templates"
)

// defaultStartCmd is the command-mode default: install deps then run the dev
// server, binding the host port xdev allocated (expanded by the shell from the
// PORT env var the supervisor sets).
const defaultStartCmd = `npm install && npm run dev -- --host 127.0.0.1 --port $PORT --strictPort`

// Go apps are always command-mode: build a binary with the system Go toolchain,
// then run it on the allocated port (read from $PORT by the scaffold).
const (
	defaultGoBuildCmd = `go build -o app .`
	defaultGoStartCmd = `./app`
)

// A binary app runs whatever executable CI uploaded; ./app is only the default
// name, and the start command can say anything else (`./bpm-api`).
const defaultBinaryStartCmd = `./app`

// Port range xdev allocates host ports from (Phase 1 exposes apps directly;
// Phase 2 moves them behind the shared Caddy proxy).
const (
	portMin = 20000
	portMax = 29999
)

// composeTimeout is generous because the first `up` may pull an image.
const composeTimeout = 5 * time.Minute

// Service holds dependencies for app operations.
type Service struct {
	store *store.Store
	sel   *runtime.Selector
	sup   *hostproc.Supervisor // supervises static (host) apps
	wpDir string               // data/wp — shared WP core + site docroots (wphost.go)
	keys  *secrets.Box         // seals git deploy keys; nil = private repos unavailable
	// backups is <data>/backups, where a deploy writes its pre-migration
	// database dump. Set by SetBackupsRoot; "" disables the dump.
	backups string
	// acmeDir is ngx's ACME state directory, where mail apps' TLS certificates
	// are copied from (mailcerts.go). "" disables that.
	acmeDir string
	// clone overrides how a git-backed app is first populated; nil means
	// gitsrc.Clone. See Service.cloneFn.
	clone func(context.Context, string, gitsrc.Source) error
	// deploying is the set of apps with a deploy running, so a second trigger
	// is refused rather than allowed to build over the first.
	deploying inflight
	// reach is how this install is reached from outside — see address.go. The
	// zero value is the old behaviour exactly: no public host, so every app is
	// given a hostname and port URLs fall back to loopback.
	reach Reach
}

// New creates an app Service. wpDir is the absolute data/wp directory used by
// the shared WordPress host; keys encrypts the deploy keys of git-backed apps
// and may be nil, in which case only public repositories can be used.
func New(st *store.Store, sel *runtime.Selector, sup *hostproc.Supervisor, wpDir string, keys *secrets.Box) *Service {
	return &Service{store: st, sel: sel, sup: sup, wpDir: wpDir, keys: keys}
}

// Secrets exposes the seal used for deploy keys, so the handler that generates
// one before an app exists can store it the same way.
func (s *Service) Secrets() *secrets.Box { return s.keys }

// SetReach tells the service how this install is reached from outside, so a
// Laravel app's APP_URL is written to match. Set once at startup from config.
func (s *Service) SetReach(r Reach) { s.reach = r }

// Reach returns it, for the handlers that render the same address in the UI.
func (s *Service) Reach() Reach { return s.reach }

// SetBackupsRoot tells the service where backup archives live, so a deploy can
// put its pre-migration database dump beside them and the existing
// list/download flow picks it up. Empty (the zero value) disables the dump:
// without somewhere to write it there is nothing to take.
func (s *Service) SetBackupsRoot(dir string) { s.backups = dir }

// CreateOpts carries the fields the UI collects for a new app. The static-only
// fields are ignored for container types.
type CreateOpts struct {
	Name     string
	Type     string
	Domain   string
	CPULimit float64 // cores; 0 = unlimited (container apps only)
	MemLimit int64   // bytes; 0 = unlimited (container apps only)

	// Port is the host port the user picked for the app's own server — the
	// one behind its domain, ${PORT} for a compose file. 0 lets xdev pick one
	// from its range. Only types that run something take one: a proxy route,
	// a shared-host WordPress docroot and a file-served static app have no
	// port to choose, and asking for one there is refused.
	Port int

	// LaravelServer picks a laravel app's PHP server: store.LaravelSwoole
	// (or blank) for Octane/Swoole, store.LaravelFPM for php-fpm. Ignored by
	// every other type.
	LaravelServer string

	// Static-app config (see store.App).
	ServeMode string // serve | command (default serve)
	RootDir   string
	BuildCmd  string
	StartCmd  string

	// SourceDir points a host app (static, go) at a directory that already
	// exists on the host — "/home/li/ui/xyz" — instead of one created under the
	// project. Blank keeps the default <project.dir>/<app-slug>.
	SourceDir string

	// Git makes a host app a clone of a repository instead: xdev fills the app
	// directory from it and keeps it current with Deploy. Mutually exclusive
	// with SourceDir.
	Git GitOpts

	// Upload is a .zip or .tar.gz of the user's own code, unpacked into a host
	// app's folder in place of the starter scaffold. The third way to say where
	// a static app's code comes from, alongside SourceDir and Git, and mutually
	// exclusive with both.
	//
	// Distinct from Archive below: that restores an xdev backup of an app that
	// already existed, and applies to every type. This is just code.
	Upload io.Reader

	// JoinApp is another app in the project whose private network a container
	// binary joins, so it reaches that app's services (its db) by name. 0 = none.
	JoinApp int64
	// DBFrom is another app whose database on the shared server a binary app
	// uses (DBMode "shared"), instead of a new one of its own. 0 = its own.
	DBFrom int64
	// DBURL is the external database a binary app connects to (DBMode
	// "external"): mysql://user:pass@host:3306/db, or postgres://.
	DBURL string

	// Archive, when set, is a .tar.gz backup unpacked over the new app's files
	// (after any scaffold, so the archive wins) before its first start.
	Archive io.Reader

	// Progress, when set, is called as each step of the create finishes. Create
	// is slow — a clone, an image pull, composer — and the only thing the UI can
	// otherwise show is a spinner. Optional: nil means nobody is watching.
	Progress ProgressFunc

	// Proxy-only: URL the domain forwards to (http(s)://host[:port]).
	Upstream string
	// Proxy-only: don't verify an https Upstream's certificate.
	UpstreamInsecure bool

	// Any type: request paths on the app's domains that go to another app
	// ("/api/*, /adm*"), and which app. Both blank sends none. The same as the
	// settings page's "Send paths to another app".
	ForwardPaths string
	ForwardTo    int64

	// Compose-only: the docker-compose.yml / compose.yml the user supplied
	// (pasted or uploaded). Blank means "scaffold the starter compose file".
	ComposeFile string

	// Compose-only: hostnames for domains 2..N, in slot order — domain 1 is
	// Domain above. xdev allocates one host port per domain and writes them as
	// ${PORT}/${PORT_1}…${PORT_N} for the file to publish, so ExtraDomains[0]
	// is the domain routed to ${PORT_2}. Blanks are rejected rather than
	// skipped: dropping one would renumber the slots after it.
	ExtraDomains []string

	// Laravel-only: hostname for the Adminer DB UI (blank = adminer.<app-domain>).
	AdminerDomain string

	// NoAdminer leaves the bundled Adminer out of a Laravel app: no container,
	// no host port, no hostname. Negative because Adminer is the default — an
	// app is easier to work on with a database client than without one, and a
	// caller that has never heard of this field should get the same app it
	// always got. Switchable afterwards either way (see SetAdminer).
	NoAdminer bool

	// Database mode for wordpress/laravel: "shared" (default — one platform
	// xdev-db MariaDB) or "dedicated" (per-app db service).
	DBMode string

	// WordPress-only: "shared" (default — a docroot served by the platform
	// wp-host, always on the shared DB) or "separate" (the pre-existing
	// per-app WordPress container stack).
	WPMode string
}

// UsesDB reports whether an app type carries a MariaDB (and can therefore opt
// into the shared server). Exported because the settings page shows an app's
// database, and that question has one answer.
func UsesDB(appType string) bool { return appType == "wordpress" || appType == "laravel" }

// secondaryPrefix returns the default hostname prefix for a type's extra
// proxied HTTP UI (rql for laravel, the Stalwart admin for mail);
// "" means the type has none.
func secondaryPrefix(appType string) string {
	switch appType {
	case "laravel":
		return "rql"
	case "mail":
		return "admin"
	}
	return ""
}

// Create persists a new app, writes its files, and starts it. It returns the
// saved app even if the initial start fails, with the error, so the UI can show
// the app in an error state rather than losing it.
func (s *Service) Create(projectID int64, opts CreateOpts) (store.App, error) {
	proj, err := s.store.ProjectByID(projectID)
	if err != nil {
		return store.App{}, err
	}
	// Apps run on their project's pinned engine, so the project's network and
	// its apps always agree even if the global default is switched later.
	appEngine := proj.Engine
	if appEngine == "" {
		appEngine = string(s.sel.Current())
	}
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		return store.App{}, errors.New("app name is required")
	}
	if !templates.IsValidType(opts.Type) {
		return store.App{}, fmt.Errorf("app type %q is not available yet", opts.Type)
	}

	slug := naming.Unique(name, func(c string) bool { return s.store.AppSlugExists(projectID, c) })

	// Domain is free-form and may list several hostnames, comma-separated — they
	// all serve this app. If left blank, default to the project's base domain
	// directly (so the first app is served at the bare domain); if that's
	// already taken, fall back to <app-slug>.<base-domain>.
	//
	// Unless this install has no domains at all. With a public host configured
	// (XDEV_PUBLIC_HOST — a server reached by IP), a blank domain field is a
	// decision rather than an omission: the app is reached at its published
	// port, and inventing a hostname for it would only produce a dead link, a
	// route Caddy cannot serve, and — for Laravel — an APP_URL pointing at a
	// name that resolves nowhere.
	hosts, err := parseHosts(opts.Domain)
	if err != nil {
		return store.App{}, err
	}
	// A project with no base domain has no name to derive one from, so a blank
	// domain field means the app is reached at its port — the same answer the
	// port-only mode gives.
	//
	// Stated here rather than left to ReplaceAppDomains, which does drop an
	// empty hostname on its way to the table. That filter is the last line of
	// defence, not the decision: without this the app would carry hosts = [""]
	// through the rest of Create, and report "publish " with nothing after it
	// as one of its progress steps.
	if len(hosts) == 0 && !s.reach.PortOnly() && proj.BaseDomain != "" {
		fallback := proj.BaseDomain
		if s.store.DomainOwner(fallback) != 0 {
			fallback = slug + "." + proj.BaseDomain
		}
		hosts = []string{fallback}
	}
	for _, h := range hosts {
		if owner := s.store.DomainOwner(h); owner != 0 {
			return store.App{}, fmt.Errorf("domain %q is already in use", h)
		}
	}
	// The first name is the app's own: what the UI links to, and what the other
	// hostnames are checked against for collisions. "" is a port-only app.
	domain := ""
	if len(hosts) > 0 {
		domain = hosts[0]
	}

	// Build the app row + on-disk layout, branching on execution model.
	appDir := filepath.Join(proj.Dir, slug)
	app := store.App{
		ProjectID: projectID,
		Name:      name,
		Slug:      slug,
		Type:      opts.Type,
		Status:    store.AppStopped,
		Domain:    domain,
		Runtime:   appEngine,
	}
	// Paths sent to another app: checked before anything is laid out on disk.
	if app.ForwardPaths, app.ForwardTo, err = s.validForward(app, opts.ForwardPaths, opts.ForwardTo); err != nil {
		return store.App{}, err
	}
	// Recorded only for laravel, so a non-laravel row never carries a server it
	// does not have. Stored resolved rather than raw: the settings page and the
	// compose regeneration both read this column, and a blank that means Swoole
	// is one more thing for each of them to remember.
	if opts.Type == "laravel" {
		app.LaravelServer = store.LaravelServerOr(opts.LaravelServer)
	}
	// A binary's mode decides whether it is a host process or a container app,
	// which everything below branches on (IsHostProc), so it is set first.
	if opts.Type == store.TypeBinary {
		app.ServeMode = store.ServeCommand
		if opts.ServeMode == store.ServeContainer {
			app.ServeMode = store.ServeContainer
		}
	}

	// A host app may live in a directory the user already has instead of one
	// xdev creates. Resolve it before anything is written: it decides where every
	// later step reads and writes, and a bad path should fail while there is
	// still nothing to unwind.
	if app.IsHostProc() {
		if app.SourceDir, err = validSourceDir(opts.SourceDir); err != nil {
			return store.App{}, err
		}
		if app.SourceDir != "" {
			appDir = app.SourceDir
		}
	}
	// Unwinding a failed create removes what xdev laid down. An external
	// directory is not that: it existed before this app and outlives it.
	discard := func() {
		if !app.IsExternalDir() {
			os.RemoveAll(appDir)
		}
	}

	// adminerPort is allocated by layoutContainer for types that ship Adminer;
	// composeExtras are the secondary port -> hostname routes a compose app asked
	// for. Both are attached as domain rows once the app row exists.
	var adminerPort int
	var composeExtras []composeRoute
	// Which types can be deployed from a repository. Static and go check this
	// themselves further down; among container types only laravel has the
	// deploy sequence (composer, migrate, octane) that makes a checkout mean
	// anything. Refusing here keeps a repository from being cloned into a stack
	// that would ignore it.
	if strings.TrimSpace(opts.Git.URL) != "" && !canDeployFromGit(opts.Type) {
		return store.App{}, fmt.Errorf("a %s app cannot be deployed from a repository — static, go, binary and laravel apps can", opts.Type)
	}
	// A container binary is never built here: a static Linux executable for the
	// engine's architecture is a CI job, so it is deployed by upload only.
	if strings.TrimSpace(opts.Git.URL) != "" && app.IsBinaryContainer() {
		return store.App{}, errors.New("a binary run in a container is deployed by upload (CI builds it) — run it directly to build from a repository")
	}
	// Uploaded code goes into an app that *is* its files. A container type
	// builds its own from an image, so an archive would be unpacked into a
	// directory nothing reads — better to say so than to accept the upload and
	// quietly drop it.
	if opts.Upload != nil && opts.Type != store.TypeStatic && opts.Type != store.TypeGo && opts.Type != store.TypeBinary {
		return store.App{}, fmt.Errorf("a %s app cannot be created from an uploaded archive — static, Go and binary apps can", opts.Type)
	}
	if opts.Port != 0 && !takesPort(opts) {
		return store.App{}, fmt.Errorf("a %s app has no port of its own to choose — leave the port blank", describeType(opts))
	}
	// Checked again when the port is taken, but asked now as well: a clone or
	// an image pull is a long way to go to find out the port was busy.
	if opts.Port != 0 {
		if err := s.checkChosenPort(opts.Port); err != nil {
			return store.App{}, err
		}
	}
	switch {
	case opts.Type == store.TypeProxy:
		// Proxy apps are only a Caddy route to another server: no container,
		// process, port, or on-disk layout — just a validated upstream URL.
		app.Upstream, err = validUpstream(opts.Upstream)
		if err != nil {
			return store.App{}, err
		}
		app.UpstreamInsecure = opts.UpstreamInsecure
	case app.IsBinaryContainer():
		if err := s.layoutBinaryContainer(&app, &opts, proj, appDir); err != nil {
			return store.App{}, err
		}
	case app.IsHostProc():
		if err := s.layoutStatic(&app, &opts, appDir); err != nil {
			return store.App{}, err
		}
		// Opt-in shared database: provision it on xdev-db and drop the credentials
		// into the app's .env, which the supervisor already layers into the
		// process environment (staticEnv) — so the app just reads DB_* from env.
		if (opts.DBMode == store.DBShared || opts.DBMode == store.DBExternal) && app.Type == store.TypeBinary {
			conn, err := s.binaryDB(&app, &opts, proj)
			if err == nil {
				err = writeDBEnv(filepath.Join(appDir, ".env"), conn.envBlock())
			}
			if err != nil {
				discard()
				return store.App{}, err
			}
		} else if opts.DBMode == store.DBDedicated && app.Type == store.TypeBinary {
			discard()
			return store.App{}, errors.New("a dedicated database runs in a container — choose \"In a container\", or a shared database")
		} else if opts.DBMode == store.DBShared {
			if err := s.provisionHostAppDB(&app, proj, appDir); err != nil {
				discard()
				return store.App{}, err
			}
		}
	case opts.Type == store.TypeCompose:
		// Bring-your-own compose: the user's file is the stack. xdev writes the
		// same _/ + app/ layout around it and allocates one host port per domain
		// asked for, which the file publishes as ${PORT}/${PORT_n}.
		composeExtras, err = s.layoutCompose(&app, &opts, proj, appDir, hosts)
		if err != nil {
			return store.App{}, err
		}
	case opts.Type == "wordpress" && opts.WPMode != "separate":
		// Shared-host WordPress (default): no container or compose of its own —
		// a docroot under data/wp/sites served by the platform wp-host, with its
		// database always on the shared xdev-db.
		if err := s.layoutWPShared(&app, proj); err != nil {
			return store.App{}, err
		}
	default:
		adminerPort, err = s.layoutContainer(&app, &opts, proj, appDir)
		if err != nil {
			return store.App{}, err
		}
	}

	// Import: unpack the supplied backup over the app's files. Proxy apps have
	// no directory, so there is nothing to import into.
	if opts.Archive != nil && !app.IsProxy() {
		target := appDir
		if app.IsSharedWP() {
			target = s.wpSiteDir(proj.Slug, app.Slug) // docroot, not <project>/<slug>
		}
		if err := extractAppArchive(opts.Archive, target, unpacksAll(app)); err != nil {
			discard()
			return store.App{}, fmt.Errorf("import archive: %w", err)
		}
	}

	// Resolve the Adminer hostname up front so a collision fails before we
	// persist anything.
	//
	// A port-only app gets no Adminer hostname — but it does keep the port, so
	// Adminer is still reachable at http://<public host>:<adminer port>. The
	// service exists either way; only the route does not.
	var adminerDomain string
	if adminerPort > 0 {
		adminerDomain = normalizeHost(opts.AdminerDomain)
		// Derived from the app's own hostname, when it has one. A port-only app
		// has none to derive from, and gets none — but it keeps the port, so
		// Adminer is still reachable at http://<public host>:<adminer port>.
		// The service exists either way; only the route does not.
		if adminerDomain == "" && domain != "" {
			adminerDomain = secondaryPrefix(opts.Type) + "." + domain
		}
	}
	if adminerDomain != "" {
		if err := validHost(adminerDomain); err != nil {
			discard()
			return store.App{}, err
		}
		if owner := s.store.DomainOwner(adminerDomain); owner != 0 {
			discard()
			return store.App{}, fmt.Errorf("domain %q is already in use", adminerDomain)
		}
	}

	saved, err := s.store.CreateApp(app)
	if err != nil {
		discard()
		if app.WPMode == store.WPShared {
			// Unwind the shared-site provisioning too (docroot + database).
			os.RemoveAll(s.wpSiteDir(proj.Slug, app.Slug))
			ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
			defer cancel()
			s.dropSharedDB(ctx, runtime.Engine(app.Runtime), SharedDBName(proj.Slug, app.Slug))
		}
		return store.App{}, err
	}

	// The deploy key was generated before the app existed (the only order that
	// lets its public half reach GitHub before the first clone); now that the row
	// is here, it has an owner. The clone already succeeded with this key, so a
	// failure to bind is a lost association, not a broken app — log it.
	if saved.IsGit() && opts.Git.KeyID > 0 {
		if err := s.store.BindDeployKey(opts.Git.KeyID, saved.ID); err != nil {
			log.Printf("bind deploy key %d to app %d: %v", opts.Git.KeyID, saved.ID, err)
		}
	}
	if saved.IsGit() {
		// codeDir, not appDir: a container app's checkout is app/, and reading
		// the app directory would just fail and leave the app looking as though
		// it had never deployed.
		ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
		if sha, err := gitsrc.HeadSHA(ctx, s.codeDir(saved)); err == nil {
			s.store.SetDeployed(saved.ID, sha)
		}
		cancel()
	}

	// Bring the app up *before* publishing its hostnames.
	//
	// A domain row is live routing: the next reconcile points Caddy at this app
	// and asks Let's Encrypt for a certificate. Doing that first means a failed
	// create leaves the hostname resolving to a 502 — and burns an ACME issuance
	// for a site that does not exist. So the domains go on last, once there is
	// something behind them, and a failure below leaves the name unclaimed.
	// A binary app created with no code has nothing to run until CI's first
	// upload, which starts it. Starting now would only crash-loop.
	if saved.Type == store.TypeBinary && opts.Upload == nil && !saved.IsGit() && saved.SourceDir == "" {
		opts.Progress.report("start the stack", "waiting for the first upload")
	} else {
		opts.Progress.report("start the stack", "")
		if err := s.Start(saved.ID); err != nil {
			return saved, err
		}
		opts.Progress.report("start the stack", "containers created")
	}
	// A container app cloned from a repository has no vendor/ — repositories
	// gitignore it — and the production image cannot boot Octane without one.
	// `compose up -d` still succeeds, because creating a container that then
	// exits is not an error to compose, so without this the app is created
	// looking healthy and answers 502. Run the same sequence a deploy runs.
	if saved.IsGit() && !saved.IsHostProc() {
		fresh, err := s.store.AppByID(saved.ID)
		if err != nil {
			return saved, err
		}
		// Recorded like any other deploy, so the first build is inspectable
		// afterwards instead of existing only in whatever error text the browser
		// happened to show. It is the build most likely to fail, and the one
		// nobody is watching a log for.
		depID, derr := s.store.StartDeployment(saved.ID, store.DeployCreate)
		out, err := s.deployContainer(fresh, opts.Progress)
		if derr == nil {
			status, msg := store.DeployOK, "first build"
			if err != nil {
				status, msg = store.DeployFailed, firstLine(err.Error())
			}
			s.store.FinishDeployment(depID, status, fresh.DeployedSHA, msg, tailLog(out, err))
		}
		if err != nil {
			s.store.SetAppStatus(saved.ID, store.AppError)
			return saved, fmt.Errorf("the app was created and its repository cloned, but the first build failed: %w\n\n%s", err, out)
		}
	}

	// Attach the chosen hostnames for the reverse proxy. Local projects get an
	// internally-issued cert; prod uses ACME (Phase 4).
	opts.Progress.report("publish "+strings.Join(hosts, ", "), "")
	sslMode, isLocal := "internal", true
	if proj.Environment == "prod" {
		sslMode, isLocal = "letsencrypt", false
	}
	if err := s.store.ReplaceAppDomains(saved.ID, hosts, nil, isLocal, sslMode); err != nil {
		// Non-fatal: the app still runs on its host port even without a domain.
		log.Printf("attach domains %s to app %d: %v", strings.Join(hosts, ", "), saved.ID, err)
	}
	// Attach the Adminer hostname → its own host port (a secondary route).
	if adminerDomain != "" {
		if err := s.store.CreateDomain(saved.ID, adminerDomain, isLocal, sslMode, adminerPort); err != nil {
			log.Printf("attach adminer domain %s to app %d: %v", adminerDomain, saved.ID, err)
		}
	}
	// A compose app's other published ports, each on the hostname it was given.
	for _, r := range composeExtras {
		if err := s.store.CreateDomain(saved.ID, r.Host, isLocal, sslMode, r.Port); err != nil {
			log.Printf("attach domain %s (port %d) to app %d: %v", r.Host, r.Port, saved.ID, err)
		}
	}
	return s.store.AppByID(saved.ID)
}

// layoutContainer builds a container app's _/compose.yml + app/ layout and sets
// the port, limits, and compose path on the app row. For types that ship extra
// infra (Adminer, db config, an init.sh entrypoint) it also writes those into
// _/, creates the _volumes/ bind-mount dirs, and allocates a second host port
// for Adminer — returned so the caller can attach its route.
func (s *Service) layoutContainer(app *store.App, opts *CreateOpts, proj store.Project, appDir string) (adminerPort int, err error) {
	ports := 1
	// The secondary UI is optional only where it is a convenience. Laravel's
	// Adminer can be left out — an app that talks to its database perfectly well
	// without a database client on a public hostname — while the mail server's
	// admin console cannot, since there would then be no way to administer the
	// server at all.
	if secondaryPrefix(opts.Type) != "" && !(opts.NoAdminer && opts.Type == "laravel") {
		ports = 2
	}
	alloc, err := s.appPorts(ports, opts.Port)
	if err != nil {
		return 0, err
	}
	port := alloc[0]
	if ports == 2 {
		adminerPort = alloc[1]
	}

	// Shared-database mode (default for db-backed types): provision the app's
	// database/user on the platform xdev-db server before writing any files, so
	// a provisioning failure leaves nothing to clean up. The rendered compose
	// then drops its db service and joins xdev_shared instead.
	shared := UsesDB(opts.Type) && opts.DBMode != "dedicated"
	var dbName, dbPass string
	if shared {
		ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
		defer cancel()
		dbName = SharedDBName(proj.Slug, app.Slug)
		dbPass, err = s.provisionSharedDB(ctx, runtime.Engine(app.Runtime), dbName)
		if err != nil {
			return 0, err
		}
		app.DBMode = store.DBShared
	}

	underscore := filepath.Join(appDir, "_")
	content := filepath.Join(appDir, "app")
	dirs := []string{underscore, content}
	if opts.Type == "laravel" {
		// Redis (and the dedicated MariaDB, if any) persist under _volumes/
		// (bizepp format); podman needs the host dirs to pre-exist.
		dirs = append(dirs, filepath.Join(appDir, "_volumes", "redis"))
		if !shared {
			dirs = append(dirs, filepath.Join(appDir, "_volumes", "mysql"))
		}
		// storage/ lives beside the checkout, not in it, so a deploy that
		// resets app/ hard cannot take uploads, sessions and logs with it.
		// Laravel refuses to boot without the framework subdirectories, and it
		// only creates them itself when it installs — which a cloned app never
		// does — so they are made here.
		for _, sub := range laravelStorageDirs {
			dirs = append(dirs, filepath.Join(appDir, "_volumes", "storage", sub))
		}
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return 0, err
		}
	}

	// Laravel picks its image per environment and per host architecture; log any
	// substitution here, where it happens once per app, rather than leaving the
	// operator to notice the compose file names something they didn't ask for.
	var appImage, server string
	if opts.Type == "laravel" {
		server = store.LaravelServerOr(opts.LaravelServer)
		if server == store.LaravelFPM {
			// One image, published for both architectures, so none of the
			// detection the Swoole tags need applies.
			appImage = templates.ResolveLaravelFPMImage(proj.Environment)
		} else {
			engine := runtime.Engine(app.Runtime)
			if engine == "" {
				engine = s.sel.Current()
			}
			ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
			var reason string
			appImage, reason = laravelImage(ctx, engine, proj.Environment)
			cancel()
			if reason != "" {
				log.Printf("app %s/%s: %s", proj.Slug, app.Slug, reason)
			}
		}
	}

	composeStr, err := templates.RenderCompose(opts.Type, templates.Data{
		ProjectSlug: proj.Slug,
		NetworkName: proj.NetworkName,
		AppSlug:     app.Slug,
		AppType:     opts.Type,
		Env:         proj.Environment,
		Server:      server,
		AppImage:    appImage,
		HostPort:    port,
		AdminerPort: adminerPort,
		CPULimit:    opts.CPULimit,
		MemLimit:    opts.MemLimit,
		SharedDB:    shared,
		DBName:      dbName,
		DBPass:      dbPass,
	})
	if err != nil {
		os.RemoveAll(appDir)
		return 0, err
	}
	composePath := filepath.Join(underscore, "compose.yml")
	if err := os.WriteFile(composePath, []byte(composeStr), 0o644); err != nil {
		os.RemoveAll(appDir)
		return 0, err
	}
	// Write compose support files (init.sh, db config) into _/, preserving their
	// subdirs. init.sh must be executable.
	if err := s.writeInfra(opts.Type, underscore); err != nil {
		os.RemoveAll(appDir)
		return 0, err
	}
	// A prod mail server's ports come from _/.env; high ones while another
	// mail server still holds the standard ports (a migration).
	// _/tls/ is bind-mounted into the mail server (mailcerts.go); podman
	// refuses a mount whose source does not exist.
	if opts.Type == "mail" {
		if err := os.MkdirAll(filepath.Join(underscore, "tls"), 0o700); err != nil {
			os.RemoveAll(appDir)
			return 0, err
		}
	}
	if opts.Type == "mail" && proj.Environment == "prod" {
		if err := writeMailEnv(underscore); err != nil {
			os.RemoveAll(appDir)
			return 0, err
		}
	}
	// The .env the container sees, written outside app/ so a deploy cannot
	// delete the app key with the checkout.
	if opts.Type == "laravel" {
		if err := writeLaravelEnv(underscore, app.Name, s.reach.Address(*app), shared, dbName, dbPass); err != nil {
			os.RemoveAll(appDir)
			return 0, err
		}
	}
	// The code: either cloned from a repository into app/, or the type's own
	// scaffold. A repository replaces the scaffold rather than landing beside
	// it — git needs an empty target, and a starter file the user never asked
	// for would be the first thing a deploy deleted anyway.
	if strings.TrimSpace(opts.Git.URL) != "" {
		opts.Progress.report("git clone "+opts.Git.URL, "")
		if err := s.cloneRepo(app, opts, content); err != nil {
			os.RemoveAll(appDir)
			return 0, err
		}
		opts.Progress.report("git clone "+opts.Git.URL, "cloned into "+content)
	} else if err := s.writeScaffold(opts.Type, content); err != nil {
		// Drop scaffold content (placeholder index.html etc.) without clobbering
		// anything already present.
		os.RemoveAll(appDir)
		return 0, err
	}
	app.Port = port
	app.CPULimit = opts.CPULimit
	app.MemLimit = opts.MemLimit
	app.ComposePath = composePath
	return adminerPort, nil
}

// writeInfra copies an app type's infra files into its _/ directory (init.sh
// gets the executable bit). No-op for types without an infra/ dir.
func (s *Service) writeInfra(appType, underscore string) error {
	files, err := templates.InfraFiles(appType)
	if err != nil {
		return err
	}
	for rel, data := range files {
		dest := filepath.Join(underscore, rel)
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(rel, ".sh") {
			mode = 0o755
		}
		// An empty directory here is the engine's doing, not a user's: a bind
		// mount whose source does not exist gets one created for it, and the
		// container then fails to start because a directory cannot be mounted
		// over a file. Left in place it would also make WriteFile fail with
		// "is a directory" forever after. Only an empty one is removed — a
		// directory with anything in it is somebody's data, not an artifact.
		if fi, err := os.Stat(dest); err == nil && fi.IsDir() {
			if err := os.Remove(dest); err != nil {
				return fmt.Errorf("%s exists as a directory and could not be replaced with the file: %w", dest, err)
			}
		}
		if err := os.WriteFile(dest, data, mode); err != nil {
			return err
		}
	}
	return nil
}

// layoutStatic builds a host app's folder — code lives directly inside, with
// no _/ or app/ subdirectories — and records its serve config. Command-mode
// apps (all go apps, and static apps that ask for it) get a host port for their
// server; serve-mode apps are file-served by Caddy and need none.
//
// An app pointed at an existing directory (app.SourceDir) gets the config but
// none of the content: no scaffold, no placeholder, nothing removed on failure.
// The directory is already somebody's project — dropping a starter Vite app or
// an index.html into it would be xdev overwriting work it didn't create.
func (s *Service) layoutStatic(app *store.App, opts *CreateOpts, appDir string) error {
	external := app.IsExternalDir()
	fromGit := strings.TrimSpace(opts.Git.URL) != ""
	fromUpload := opts.Upload != nil
	if external && fromGit {
		// A deploy is `git reset --hard`. Doing that to a folder the user owns is
		// the one thing the external-directory feature exists to prevent.
		return errors.New("choose one source: a repository xdev clones, or a folder you already have — a repository is deployed with a hard reset, which xdev will not do to your own folder")
	}
	if fromUpload && (external || fromGit) {
		// Unpacking over either one would destroy what makes it that source: the
		// user's own files in a folder xdev promised not to touch, or a checkout
		// whose next deploy would throw the upload away again.
		return errors.New("choose one source: an archive you upload, a repository xdev clones, or a folder you already have")
	}
	if !external {
		if err := os.MkdirAll(appDir, 0o755); err != nil {
			return err
		}
	}
	// Only clean up a directory xdev made (validSourceDir already proved an
	// external one exists, so there is nothing to create and nothing to undo).
	discard := func() {
		if !external {
			os.RemoveAll(appDir)
		}
	}
	if fromGit {
		if err := s.cloneRepo(app, opts, appDir); err != nil {
			discard()
			return err
		}
	}
	if fromUpload {
		if err := extractUpload(opts.Upload, appDir); err != nil {
			discard()
			return fmt.Errorf("unpack the uploaded code: %w", err)
		}
	}
	mode := opts.ServeMode
	if mode != store.ServeCommand {
		mode = store.ServeStatic
	}
	if app.Type == store.TypeGo || app.Type == store.TypeBinary {
		mode = store.ServeCommand // a built binary we supervise
	}
	app.ServeMode = mode
	app.RootDir = strings.Trim(strings.TrimSpace(opts.RootDir), "/")
	app.BuildCmd = strings.TrimSpace(opts.BuildCmd)

	// A repository says how it is built, so fill in what the form left blank
	// from its package.json rather than making the user work it out. Anything
	// they did type wins.
	if fromGit && app.Type == store.TypeStatic {
		build := detectNodeBuild(filepath.Join(appDir, app.GitSubdir))
		if app.BuildCmd == "" {
			app.BuildCmd = build.Command
		}
		if mode == store.ServeStatic && app.RootDir == "" {
			// RootDir is always relative to the app directory, so a monorepo's
			// output is <subdir>/<outdir> — the route builder joins it to the app
			// dir and knows nothing about repositories.
			app.RootDir = strings.Trim(filepath.Join(app.GitSubdir, build.OutDir), "/")
		}
	}

	switch mode {
	case store.ServeCommand:
		app.StartCmd = strings.TrimSpace(opts.StartCmd)
		if app.Type == store.TypeGo {
			if app.BuildCmd == "" {
				app.BuildCmd = defaultGoBuildCmd
			}
			if app.StartCmd == "" {
				app.StartCmd = defaultGoStartCmd
			}
		} else if app.Type == store.TypeBinary {
			if app.StartCmd == "" {
				app.StartCmd = defaultBinaryStartCmd
			}
		} else if app.StartCmd == "" {
			app.StartCmd = defaultStartCmd
		}
		ports, err := s.appPorts(1, opts.Port)
		if err != nil {
			discard()
			return err
		}
		app.Port = ports[0]
		if external || fromGit || fromUpload || app.Type == store.TypeBinary {
			break // the code is already there (folder, clone, upload) — or, for a binary, CI's first upload brings it
		}
		// Drop a runnable starter directly in the folder (Vite for static, a
		// net/http server for go), skipping any files the user already added, so
		// the default build/start commands work on first start.
		if err := s.writeScaffold(app.Type, appDir); err != nil {
			discard()
			return err
		}
	case store.ServeStatic:
		if external || fromGit || fromUpload {
			break
		}
		// Drop a friendly placeholder if the served dir has no index yet, so the
		// domain shows something before the user adds their files.
		s.writeStaticPlaceholder(filepath.Join(appDir, app.RootDir), app.Name)
	}
	return nil
}

// provisionHostAppDB gives a host-process app its own database and user on the
// shared xdev-db server and writes the connection details into <appDir>/.env.
// Host processes can't resolve the container hostname, so they get the server's
// published loopback port instead of xdev-db:3306.
func (s *Service) provisionHostAppDB(app *store.App, proj store.Project, appDir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	engine := runtime.Engine(app.Runtime)
	// app.Port is allocated but not persisted yet — keep the server off it.
	dbPort, err := s.sharedDBHostPort(ctx, engine, app.Port)
	if err != nil {
		return err
	}
	name := SharedDBName(proj.Slug, app.Slug)
	pass, err := s.provisionSharedDB(ctx, engine, name)
	if err != nil {
		return err
	}
	app.DBMode = store.DBShared
	return writeDBEnv(filepath.Join(appDir, ".env"), dbEnvFile(name, pass, dbPort))
}

// writeDBEnv puts the generated DB_* block in the app's .env. A directory xdev
// created has no .env yet, so this writes one; a directory the user pointed the
// app at may already have one full of their own settings, and that file is
// appended to rather than replaced. 0600 either way: it holds a password.
func writeDBEnv(path, block string) error {
	old, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		return os.WriteFile(path, []byte(block), 0o600)
	}
	sep := "\n" // a blank line between what was there and what xdev adds
	if len(old) > 0 && !strings.HasSuffix(string(old), "\n") {
		sep = "\n\n"
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(sep + block); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// dbEnvFile renders the .env a host app gets for its shared database. DB_DSN is
// ready for database/sql with the go-sql-driver/mysql driver; the individual
// DB_* vars suit anything else.
func dbEnvFile(name, pass string, port int) string {
	return fmt.Sprintf(`# Database on the shared xdev MariaDB (created with this app).
# xdev loads these into the app's environment on start.
DB_HOST=127.0.0.1
DB_PORT=%[3]d
DB_NAME=%[1]s
DB_USER=%[1]s
DB_PASSWORD=%[2]s
DB_DSN=%[1]s:%[2]s@tcp(127.0.0.1:%[3]d)/%[1]s?parseTime=true
`, name, pass, port)
}

// writeStaticPlaceholder drops a minimal index.html into dir if one isn't there.
func (s *Service) writeStaticPlaceholder(dir, appName string) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	index := filepath.Join(dir, "index.html")
	if _, err := os.Stat(index); err == nil {
		return // don't clobber existing content
	}
	html := "<!doctype html>\n<meta charset=utf-8>\n<title>" + appName + "</title>\n" +
		"<h1>" + appName + "</h1>\n" +
		"<p>Static app served by xdev. Replace this file with your site.</p>\n"
	os.WriteFile(index, []byte(html), 0o644)
}

// Start (re)launches the app. Container apps recreate their compose stack
// (idempotent: up -d); static apps run their build step and, in command mode,
// (re)spawn their host process; proxy apps have nothing to run — running just
// means their route exists (the caller reconciles the proxy afterwards).
func (s *Service) Start(id int64) error {
	app, err := s.store.AppByID(id)
	if err != nil {
		return err
	}
	if app.IsProxy() {
		return s.store.SetAppStatus(app.ID, store.AppRunning)
	}
	if app.IsSharedWP() {
		// The site is served by the platform wp-host; make sure it's up, then
		// "running" just means the route exists.
		ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
		defer cancel()
		if _, err := s.ensureWPHost(ctx, runtime.Engine(app.Runtime)); err != nil {
			s.store.SetAppStatus(app.ID, store.AppError)
			return err
		}
		return s.store.SetAppStatus(app.ID, store.AppRunning)
	}
	if app.IsHostProc() {
		return s.startStatic(app)
	}
	if app.IsCompose() {
		// The file is the user's and may have been edited (or restored from a
		// backup) since the last start: re-read it, follow any port change, and
		// refresh the managed vars in _/.env before bringing the stack up.
		if _, err := s.prepareCompose(app); err != nil {
			s.store.SetAppStatus(app.ID, store.AppError)
			return err
		}
	}
	// A mail server loads its TLS certificates at start: bring _/tls/ current.
	if app.Type == "mail" {
		if err := s.ensureMailPublicURL(app); err != nil {
			s.store.SetAppStatus(app.ID, store.AppError)
			return err
		}
		if _, err := s.syncMailCerts(app); err != nil {
			log.Printf("app %s: %v", app.Slug, err)
		}
	}
	_, engine, workdir, pname, file, err := s.composeCtx(id)
	if err != nil {
		return err
	}
	// A Laravel stack can't scaffold itself (the image it serves from has no
	// composer), so seed app/ first if it's still empty. No-op for other apps.
	proj, err := s.store.ProjectByID(app.ProjectID)
	if err != nil {
		return err
	}
	bctx, bcancel := context.WithTimeout(context.Background(), bootstrapTimeout)
	defer bcancel()
	if err := s.ensureLaravelBootstrap(bctx, app, proj); err != nil {
		s.store.SetAppStatus(app.ID, store.AppError)
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	if _, err := runtime.Up(ctx, engine, workdir, pname, file, proj.NetworkName); err != nil {
		s.store.SetAppStatus(app.ID, store.AppError)
		return err
	}
	return s.store.SetAppStatus(app.ID, store.AppRunning)
}

// startStatic runs a static app's optional build step and, for command mode,
// (re)spawns its host process. Serve-mode apps need no process — Caddy serves
// their files — so a successful build (if any) is enough to mark them running.
func (s *Service) startStatic(app store.App) error {
	proj, err := s.store.ProjectByID(app.ProjectID)
	if err != nil {
		return err
	}
	dir := s.appDir(app)    // the project subdir, or wherever the user pointed it
	work := s.buildDir(app) // dir, or the subdirectory of a monorepo it builds from
	env := s.staticEnv(app, dir)

	// Both the build step and a supervised start command need the app's
	// toolchain on PATH; serve-mode static apps with no build step need nothing.
	// A binary needs no toolchain to run, and its build command names its own.
	if app.Type != store.TypeBinary && (app.ServeMode == store.ServeCommand || strings.TrimSpace(app.BuildCmd) != "") {
		// Name the install route for the host OS: `brew` advice on a Linux server
		// is a dead end, and the installer is the answer on both.
		bin := "node"
		if app.Type == store.TypeGo {
			bin = "go"
		}
		install := "re-run the xdev installer, or install " + bin + " manually"
		if goruntime.GOOS == "darwin" {
			install = "brew install " + bin + ", or re-run the xdev installer"
		}
		if !hostproc.Has(bin) {
			s.store.SetAppStatus(app.ID, store.AppError)
			return errors.New("system " + bin + " not found on PATH — " + install)
		}
	}

	if cmd := strings.TrimSpace(app.BuildCmd); cmd != "" {
		// A checkout pruned to its build output gets its sources back first.
		if err := restoreSources(app, dir); err != nil {
			s.store.SetAppStatus(app.ID, store.AppError)
			return err
		}
		if _, err := s.sup.RunBuild(work, cmd, env); err != nil {
			s.store.SetAppStatus(app.ID, store.AppError)
			return err
		}
		if msg := pruneAfterBuild(app, dir); msg != "" {
			log.Printf("app %s: %s", app.Slug, strings.TrimSpace(msg))
		}
	}

	if app.ServeMode == store.ServeCommand {
		name := proj.Slug + "_" + app.Slug
		// Refuse to launch onto an occupied port (e.g. an orphaned dev server from
		// a prior run). Without this, a dev server like Vite — which has no strict
		// port — silently falls back to the next free port and ends up serving a
		// different app's domain through Caddy. Fail loudly instead.
		if app.Port > 0 && !portFree(app.Port) {
			s.store.SetAppStatus(app.ID, store.AppError)
			return &PortInUseError{Port: app.Port}
		}
		if err := s.sup.Start(app.ID, name, work, app.StartCmd, env); err != nil {
			s.store.SetAppStatus(app.ID, store.AppError)
			return err
		}
	}
	return s.store.SetAppStatus(app.ID, store.AppRunning)
}

// staticEnv builds the environment for a static app's process or build step: the
// host environment (so node/npm and PATH resolve), the allocated PORT/HOST, and
// the app's own .env file (KEY=VALUE lines) layered on top.
func (s *Service) staticEnv(app store.App, dir string) []string {
	env := os.Environ()
	if app.Port > 0 {
		env = append(env, fmt.Sprintf("PORT=%d", app.Port), "HOST=127.0.0.1")
	}
	if b, err := os.ReadFile(filepath.Join(dir, ".env")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			env = append(env, line)
		}
	}
	return env
}

// ResumeStatic respawns command-mode static apps that were running before xdev
// restarted — their host processes die with xdev, unlike containers the engine
// keeps alive. Called once on boot.
func (s *Service) ResumeStatic() {
	apps, err := s.store.ResumableStaticApps()
	if err != nil {
		log.Printf("resume static apps: %v", err)
		return
	}
	for _, app := range apps {
		if err := s.startStatic(app); err != nil {
			log.Printf("resume static app %s: %v", app.Slug, err)
		}
	}
}

// Stop stops the app: container apps stop their containers (kept for a quick
// restart); static command-mode apps have their host process killed; proxy and
// shared-WP apps just go stopped (the caller's reconcile drops their route —
// the shared wp-host keeps serving other sites).
func (s *Service) Stop(id int64) error {
	app, err := s.store.AppByID(id)
	if err != nil {
		return err
	}
	if app.IsProxy() || app.IsSharedWP() {
		return s.store.SetAppStatus(id, store.AppStopped)
	}
	if app.IsHostProc() {
		s.sup.Stop(id)
		return s.store.SetAppStatus(id, store.AppStopped)
	}
	_, engine, workdir, pname, file, err := s.composeCtx(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	if _, err := runtime.Stop(ctx, engine, workdir, pname, file); err != nil {
		return err
	}
	return s.store.SetAppStatus(app.ID, store.AppStopped)
}

// Delete tears the app down, removes the app row, and deletes its directory.
// Shared-database apps get their database dumped into backupsRoot first, then
// dropped (with its user) from the shared server.
func (s *Service) Delete(id int64, backupsRoot string) (err error) {
	app, err := s.store.AppByID(id)
	if err != nil {
		return err
	}
	// The deploy key goes with the app — but only once the app is actually gone.
	// A delete that failed halfway leaves an app that still has to be able to
	// reach its repository. The key stays listed on GitHub until the user removes
	// it there; without its private half it opens nothing.
	defer func() {
		if err != nil {
			return
		}
		if derr := s.store.DeleteDeployKeysForApp(id); derr != nil {
			log.Printf("delete deploy keys for app %d: %v", id, derr)
		}
	}()
	if app.IsProxy() {
		return s.store.DeleteApp(id) // nothing on disk or in a runtime to tear down
	}
	if app.IsSharedWP() {
		// No container of its own — dump-then-drop the shared database, remove
		// the row, then the docroot under data/wp/sites.
		proj, err := s.store.ProjectByID(app.ProjectID)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
		defer cancel()
		s.archiveSharedDB(ctx, runtime.Engine(app.Runtime), app, proj.Slug, backupsRoot)
		if err := s.store.DeleteApp(id); err != nil {
			return err
		}
		os.RemoveAll(s.wpSiteDir(proj.Slug, app.Slug))
		return nil
	}
	if app.IsHostProc() {
		s.sup.Stop(id)
		dir := s.appDir(app)
		if s.ownsSharedDB(app) {
			// Same dump-then-drop as container apps, or the database outlives the
			// app that owned it.
			proj, err := s.store.ProjectByID(app.ProjectID)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
			defer cancel()
			s.archiveSharedDB(ctx, runtime.Engine(app.Runtime), app, proj.Slug, backupsRoot)
		}
		if err := s.store.DeleteApp(id); err != nil {
			return err
		}
		// Only a directory xdev created goes with the app. One the user pointed it
		// at is their working copy — deleting the app unhooks it from xdev, it does
		// not delete their code.
		if !app.IsExternalDir() && dir != "" && dir != "." && dir != "/" {
			os.RemoveAll(dir)
		}
		return nil
	}
	_, engine, workdir, pname, file, err := s.composeCtx(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	if s.ownsSharedDB(app) {
		if proj, err := s.store.ProjectByID(app.ProjectID); err == nil {
			s.archiveSharedDB(ctx, engine, app, proj.Slug, backupsRoot)
		}
	}
	// Best-effort container teardown; proceed with row/dir removal regardless.
	runtime.Down(ctx, engine, workdir, pname, file)
	if err := s.store.DeleteApp(id); err != nil {
		return err
	}
	appDir := filepath.Dir(workdir) // parent of the _/ directory
	if appDir != "" && appDir != "." && appDir != "/" {
		os.RemoveAll(appDir)
	}
	return nil
}

// RefreshStatus reconciles the stored status with reality and returns the
// up-to-date status string.
//
// Nothing calls this today — the project page's ↻ button was the only caller
// and it was removed. It is kept because it is the one place that notices a
// container or process that died out of band; wiring it into a page load or a
// ticker is the obvious way to bring that back.
func (s *Service) RefreshStatus(id int64) (string, error) {
	app, err := s.store.AppByID(id)
	if err != nil {
		return "", err
	}
	if app.IsProxy() || app.IsSharedWP() {
		return app.Status, nil // no process or container of its own to check
	}
	if app.IsHostProc() {
		// Serve-mode apps have no process; their state is whatever create/start
		// set. Command-mode apps reflect the live host process.
		status := app.Status
		if app.ServeMode == store.ServeCommand {
			status = store.AppStopped
			if s.sup.Running(id) {
				status = store.AppRunning
			}
		}
		if status != app.Status {
			s.store.SetAppStatus(app.ID, status)
		}
		return status, nil
	}
	_, engine, workdir, pname, file, err := s.composeCtx(id)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	status := store.AppStopped
	if runtime.Running(ctx, engine, workdir, pname, file) {
		status = store.AppRunning
	}
	if status != app.Status {
		s.store.SetAppStatus(app.ID, status)
	}
	return status, nil
}

// composeCtx loads an app and derives everything the runtime needs: the engine,
// the working directory (the _/ dir), the compose project name, and the file.
func (s *Service) composeCtx(id int64) (store.App, runtime.Engine, string, string, string, error) {
	app, err := s.store.AppByID(id)
	if err != nil {
		return store.App{}, "", "", "", "", err
	}
	proj, err := s.store.ProjectByID(app.ProjectID)
	if err != nil {
		return store.App{}, "", "", "", "", err
	}
	// The app's own engine wins; the global default is only the fallback for a
	// row created before projects pinned one. Asked in that order so an app that
	// knows its engine never touches the selector — which is also what lets a
	// compose stack be reasoned about without one.
	engine := runtime.Engine(app.Runtime)
	if engine == "" && s.sel != nil {
		engine = s.sel.Current()
	}
	// No engine at all is a real state (neither docker nor podman detected), and
	// this is reached from background goroutines — WriteEnv clears a Laravel
	// config cache from one. Saying so beats execing "" and beats a panic that
	// would take the whole control plane down with it.
	if engine == "" {
		return store.App{}, "", "", "", "", errors.New("no container engine is available — install docker or podman")
	}
	workdir := filepath.Dir(app.ComposePath)
	pname := proj.Slug + "_" + app.Slug
	return app, engine, workdir, pname, app.ComposePath, nil
}

// writeScaffold copies template scaffold files into the app content dir,
// skipping any that already exist. A ".tpl" suffix is stripped from the
// destination (it keeps scaffold sources like main.go out of xdev's own build).
func (s *Service) writeScaffold(appType, contentDir string) error {
	files, err := templates.ScaffoldFiles(appType)
	if err != nil {
		return err
	}
	for rel, data := range files {
		dest := filepath.Join(contentDir, strings.TrimSuffix(rel, ".tpl"))
		if _, err := os.Stat(dest); err == nil {
			continue // don't overwrite user content
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dest, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// allocPort returns a single free host port (see allocPorts).
func (s *Service) allocPort(avoid ...int) (int, error) {
	ports, err := s.allocPorts(1, avoid...)
	if err != nil {
		return 0, err
	}
	return ports[0], nil
}

// allocPorts returns n distinct free host ports in [portMin, portMax] not
// already assigned (apps + secondary-service domains) and not currently bound on
// the host. The ports avoid each other so a multi-service app (e.g. Laravel +
// Adminer) gets a clean set in one pass. Callers pass any in-flight port in
// avoid: a port picked earlier in the same create is neither in the store yet
// nor bound, so it would otherwise be handed out twice.
func (s *Service) allocPorts(n int, avoid ...int) ([]int, error) {
	used, err := s.store.UsedPorts()
	if err != nil {
		return nil, err
	}
	out := pickPorts(n, append(used, avoid...), portFree)
	if len(out) < n {
		return nil, errors.New("no free host port available in range")
	}
	return out, nil
}

// appPorts returns the n host ports a new app needs, the first being its own.
// want is the port the user chose for it (0 = none): it is checked rather than
// allocated — it may sit outside xdev's range, but it must be a port an
// unprivileged process can bind, not owned by another app, and not already
// bound on the host. The rest (Adminer, a compose stack's extra domains) are
// allocated as usual around it. avoid is passed through to the allocator.
func (s *Service) appPorts(n, want int, avoid ...int) ([]int, error) {
	if want == 0 {
		return s.allocPorts(n, avoid...)
	}
	if err := s.checkChosenPort(want); err != nil {
		return nil, err
	}
	for _, p := range avoid {
		if p == want {
			return nil, fmt.Errorf("port %d is already published elsewhere in this app — choose another", want)
		}
	}
	rest, err := s.allocPorts(n-1, append(avoid, want)...)
	if err != nil {
		return nil, err
	}
	return append([]int{want}, rest...), nil
}

// PortInUseError is a start refused because something outside xdev holds the
// app's port. The UI offers to move the app to another port (MovePort).
type PortInUseError struct{ Port int }

func (e *PortInUseError) Error() string {
	return fmt.Sprintf("port %d already in use — another process is holding it; stop it, or move the app to another port", e.Port)
}

// PortHolder names the process listening on a host port, e.g.
// "node node_modules/.bin/vite --port 20013 (pid 49062)", so the port pop-up
// can say what to stop. "" when it can't tell.
// ponytail: lsof only (macOS, most Linux installs); add a /proc/net/tcp
// reader if a server without lsof ever needs this.
func PortHolder(port int) string {
	out, err := exec.Command("lsof", "-nP", fmt.Sprintf("-iTCP:%d", port), "-sTCP:LISTEN", "-t").Output()
	if err != nil {
		return ""
	}
	pid := strings.Fields(string(out))
	if len(pid) == 0 {
		return ""
	}
	cmd, err := exec.Command("ps", "-o", "command=", "-p", pid[0]).Output()
	if err != nil {
		return "pid " + pid[0]
	}
	f := strings.Fields(string(cmd))
	if len(f) == 0 {
		return "pid " + pid[0]
	}
	f[0] = filepath.Base(f[0]) // "Python", not the framework path to it
	c := strings.Join(f, " ")
	if len(c) > 90 {
		c = c[:87] + "…"
	}
	return c + " (pid " + pid[0] + ")"
}

// FreePort suggests a host port nothing (app or process) is using.
func (s *Service) FreePort() (int, error) { return s.allocPort() }

// MovePort repoints an app that runs its own process at another host port.
// port 0 lets xdev pick one. The chosen port gets the same checks as one
// chosen at create, except that the app's current port counts as its own.
func (s *Service) MovePort(id int64, port int) (int, error) {
	app, err := s.store.AppByID(id)
	if err != nil {
		return 0, err
	}
	if app.ServeMode != store.ServeCommand || app.Port == 0 {
		return 0, fmt.Errorf("%s has no port of its own to move", app.Name)
	}
	if port == 0 {
		if port, err = s.allocPort(app.Port); err != nil {
			return 0, err
		}
	} else if port != app.Port {
		if err := validPort(port); err != nil {
			return 0, err
		}
		if err := s.portTaken(port, app.Port); err != nil {
			return 0, fmt.Errorf("port %d is already used by another app — choose another", port)
		}
		if !portFree(port) {
			return 0, &PortInUseError{Port: port}
		}
	}
	return port, s.store.SetAppPort(id, port)
}

// checkChosenPort reports why a port the user picked for a new app cannot be
// its own: nothing unprivileged could bind it, another app owns it, or
// something on the host is already listening on it.
func (s *Service) checkChosenPort(p int) error {
	if err := validPort(p); err != nil {
		return err
	}
	if err := s.portTaken(p); err != nil {
		return fmt.Errorf("port %d is already used by another app — choose another", p)
	}
	if !portFree(p) {
		return fmt.Errorf("port %d is already in use on this host — choose another, or leave it blank for xdev to pick one", p)
	}
	return nil
}

// validPort rejects a chosen port nothing could listen on: out of range, or
// below 1024, which needs root to bind and xdev runs apps unprivileged.
func validPort(p int) error {
	if p < 1024 || p > 65535 {
		return fmt.Errorf("port %d is not usable — choose one between 1024 and 65535", p)
	}
	return nil
}

// takesPort reports whether an app created with opts runs a server on a host
// port of its own, and can therefore be given one.
func takesPort(opts CreateOpts) bool {
	switch {
	case opts.Type == store.TypeProxy:
		return false
	case opts.Type == "wordpress" && opts.WPMode != "separate":
		return false
	case opts.Type == store.TypeStatic && opts.ServeMode != store.ServeCommand:
		return false
	}
	return true
}

// describeType names an app's type the way the refusal above needs to: a
// static app that serves files is a different thing from one that runs.
func describeType(opts CreateOpts) string {
	switch {
	case opts.Type == "wordpress":
		return "shared-host wordpress"
	case opts.Type == store.TypeStatic:
		return "file-served static"
	}
	return opts.Type
}

// pickPorts returns up to n ports in [portMin, portMax] that are neither taken
// nor rejected by free, never repeating one within a pass.
func pickPorts(n int, taken []int, free func(int) bool) []int {
	skip := make(map[int]bool, len(taken))
	for _, p := range taken {
		skip[p] = true
	}
	out := make([]int, 0, n)
	for p := portMin; p <= portMax && len(out) < n; p++ {
		if skip[p] || !free(p) {
			continue
		}
		out = append(out, p)
		skip[p] = true // don't hand the same port out twice in this pass
	}
	return out
}

// portFree reports whether a host port is available. It binds both the wildcard
// address (":p", all interfaces/families — how the container engine publishes
// ports) and loopback explicitly: SO_REUSEADDR lets a wildcard bind succeed on
// macOS even when something already holds 127.0.0.1:p (e.g. podman's gvproxy),
// so the wildcard check alone hands out ports that are already in use.
func portFree(p int) bool {
	for _, addr := range []string{fmt.Sprintf(":%d", p), fmt.Sprintf("127.0.0.1:%d", p)} {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return false
		}
		ln.Close()
	}
	return true
}

// validUpstream validates a proxy app's upstream at the trust boundary: it must
// parse as an http(s) URL — scheme + host[:port], optionally followed by a path
// prefix, and nothing else (no query string and no credentials). Returns the
// normalized scheme://host[:port][/path] form with any trailing slash dropped.
//
// The path is optional because an app is not always at the root of the server
// it lives on (https://mail.example.com/webmail). When one is given, xdev
// prefixes it onto every proxied request — see reverseProxyHandlers.
func validUpstream(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("upstream URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid upstream %q — use http(s)://host[:port][/path]", raw)
	}
	// Keep the escaped form (EscapedPath, not Path) so a prefix that needed
	// encoding is forwarded byte-for-byte rather than silently re-encoded.
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	if path != "" && !strings.HasPrefix(path, "/") {
		return "", fmt.Errorf("invalid upstream %q — the path must start with /", raw)
	}
	return u.Scheme + "://" + u.Host + path, nil
}

// validSourceDir checks a user-supplied app directory and returns it cleaned;
// "" (the default) means the managed <project.dir>/<app-slug>.
//
// The directory has to already exist. That is the whole guard, and it is a
// deliberate one: xdev writes into this path (a build runs there, a .env may be
// added) but never creates or deletes it, so pointing an app at a typo should
// fail here rather than quietly conjure a directory the user then wonders about.
// Home-relative paths are expanded because "~/ui/xyz" is what people type.
func validSourceDir(raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		return "", nil
	}
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot expand %q: %w", dir, err)
		}
		dir = filepath.Join(home, strings.TrimPrefix(dir, "~"))
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("app folder %q must be an absolute path (e.g. /home/li/ui/xyz)", raw)
	}
	dir = filepath.Clean(dir)
	if dir == string(filepath.Separator) {
		return "", errors.New("app folder cannot be the filesystem root")
	}
	info, err := os.Stat(dir)
	if os.IsNotExist(err) {
		return "", fmt.Errorf("app folder %q does not exist — create it first, or leave this blank to have xdev make one", dir)
	}
	if err != nil {
		return "", fmt.Errorf("app folder %q: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("app folder %q is a file, not a directory", dir)
	}
	return dir, nil
}

// normalizeHost lowercases and trims a hostname.
func normalizeHost(h string) string { return strings.TrimSpace(strings.ToLower(h)) }

// parseHosts splits an app's domain field into the hostnames it should answer
// on. One field, comma-separated, because a site is usually reached by more
// than one name — test.com, www.test.com, test.com.ng — and every one of them
// wants the same content, a certificate, and no second app to maintain.
//
// Whitespace separates too, so a pasted list works however it was spaced. Each
// name is normalized and validated, order is kept (the first is the app's
// primary domain, the one shown in the UI), and a name repeated within the list
// is an error rather than something to quietly drop — it usually means a typo
// in one of the two.
//
// Returns an empty slice for empty input; callers decide whether that is a
// default to fill in or an error.
func parseHosts(raw string) ([]string, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		host := normalizeHost(f)
		if err := validHost(host); err != nil {
			return nil, err
		}
		for _, seen := range out {
			if seen == host {
				return nil, fmt.Errorf("domain %q is listed twice", host)
			}
		}
		out = append(out, host)
	}
	return out, nil
}

// validHost does a light sanity check on a hostname (no scheme, port, or path).
func validHost(h string) error {
	if h == "" {
		return errors.New("domain is required")
	}
	if strings.HasPrefix(h, ".") || strings.HasSuffix(h, ".") {
		return fmt.Errorf("invalid domain %q", h)
	}
	for _, r := range h {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '.'
		if !ok {
			return fmt.Errorf("invalid domain %q (use letters, digits, '-' and '.')", h)
		}
	}
	return nil
}
