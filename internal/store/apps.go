package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// App statuses.
const (
	AppStopped = "stopped"
	AppRunning = "running"
	AppError   = "error"
)

// Static app types and serve modes.
const (
	TypeStatic    = "static"    // runs on system Node / served by Caddy, no container
	TypeProxy     = "proxy"     // a Caddy route to another server — no container/process/port
	TypeGo        = "go"        // built and run on the host with the system Go toolchain, no container
	TypeCompose   = "compose"   // a user-supplied docker-compose.yml / compose.yml, run as-is
	TypeBinary    = "binary"    // a compiled executable, run on the host (ServeCommand) or in busybox (ServeContainer)
	TypeLaravel   = "laravel"   // Octane (or php-fpm) + MariaDB + Redis stack, with rql bundled
	TypeWordPress = "wordpress" // its own stack, or a site on the shared WordPress host (WPMode)
	TypeMail      = "mail"      // Stalwart SMTP/IMAP with its admin console and webmail

	ServeStatic  = "serve"   // Caddy file-servers RootDir directly (no process)
	ServeCommand = "command" // xdev supervises StartCmd as a host process on Port
	// ServeContainer is a binary app run inside a busybox container instead of
	// on the host: same executable, but it can join a container network (to
	// reach another app's database) and is isolated from the host.
	ServeContainer = "container"
)

// DBShared marks an app whose database lives on the shared xdev-db MariaDB
// server instead of a per-app db service ("" = dedicated / not applicable).
const DBShared = "shared"

// DBExternal marks an app connected to a database xdev does not run (a URL the
// user gave); DBDedicated a binary app with a MariaDB service in its own stack.
// (A laravel/wordpress app's dedicated mode predates this and stays "".)
const (
	DBExternal  = "external"
	DBDedicated = "dedicated"
)

// The PHP server a laravel app runs on (migration 0015). LaravelSwoole is the
// zero value's meaning as well as its name: an app row written before the
// column existed reads as "", and must keep the Swoole stack it was built with.
const (
	LaravelSwoole = "swoole" // Octane/Swoole — framework resident per worker
	LaravelFPM    = "fpm"    // php-fpm — per-request bootstrap, idle workers reaped
)

// LaravelServerOr resolves a stored value to a server name, mapping "" (and
// anything unrecognised) to Swoole. Every reader goes through this rather than
// comparing against "" directly, so the default lives in exactly one place.
func LaravelServerOr(v string) string {
	if v == LaravelFPM {
		return LaravelFPM
	}
	return LaravelSwoole
}

// WPShared marks a WordPress app served by the shared platform wp-host (the
// xdev-wp PHP-FPM container) from data/wp/sites/ — no container, compose file,
// or port of its own ("" = separate container / not applicable).
const WPShared = "shared"

// App is one deployable component inside a project. Container apps (wordpress,
// laravel) are a compose stack; static apps run on the host (system Node or
// Caddy file-server) and carry the serve_mode/*_cmd fields instead.
type App struct {
	ID          int64
	ProjectID   int64
	Name        string
	Slug        string
	Type        string // wordpress | laravel | static
	Runtime     string // kiri | podman | docker ("" = use default)
	Status      string
	Domain      string  // full hostname this app is served at (e.g. aa.test, api.aa.test)
	CPULimit    float64 // cores; 0 = unlimited
	MemLimit    int64   // bytes; 0 = unlimited
	Port        int     // host port (0 = none)
	ComposePath string
	// Static-app config (blank for container apps; see migration 0004).
	ServeMode string // serve | command
	RootDir   string // served subdir for serve mode ("" = the app folder)
	BuildCmd  string // optional one-shot build step (system Node)
	StartCmd  string // long-lived command for command mode (system Node)
	// SourceDir points a host app at a directory the user already has, instead of
	// the one xdev would create at <project.dir>/<slug> ("" = managed; see
	// migration 0010). Absolute path, validated on the way in.
	SourceDir string
	// Git source (migration 0011): a host app whose code is a clone of a
	// repository rather than a scaffold or a folder the user points at. Mutually
	// exclusive with SourceDir — a deploy resets the working tree hard.
	GitURL      string // canonical https://host/owner/name ("" = not a git app)
	GitRef      string // branch or tag ("" = the remote's default branch)
	GitSubdir   string // build from this subdirectory ("" = the repo root)
	DeployedSHA string // commit currently built and served ("" = never deployed)
	DeployedAt  string
	// Deploy endpoints served on this app's own hostname under /_xdev/
	// (migration 0012). Both are off until switched on from the settings page.
	HookID        string // webhook path segment ("" = no webhook)
	HookSecret    string // HMAC secret shared with GitHub, encrypted at rest
	PushTokenHash string // sha256 of the CI deploy token ("" = push disabled)
	PushTokenHint string // its first few characters, for the UI
	// SkipDBDump opts a container app out of the database dump a deploy takes
	// before applying pending migrations (migration 0013). Off by default: the
	// dump is the only way back from a migration that fails halfway, since
	// files roll back with a rename and a schema does not.
	SkipDBDump bool
	// LaravelServer selects a laravel app's PHP server (migration 0015):
	// "" or LaravelSwoole for Octane/Swoole, LaravelFPM for php-fpm. Blank is
	// Swoole so apps created before the column existed keep their stack.
	LaravelServer string
	// Position orders an app among its project's apps (migration 0016). It is
	// only meaningful relative to siblings; see SetAppOrder.
	Position int
	// Proxy-app config (see migration 0007).
	Upstream string // URL the domain forwards to (http(s)://host[:port])

	// UpstreamInsecure skips verifying an https upstream's certificate: for an
	// origin with only a self-signed one. Proxy apps only; off by default.
	UpstreamInsecure bool

	// KeepOnlyBuild deletes everything in a git app's checkout but .git, .env
	// and its served folder (RootDir) after each build (migration 0021). Only
	// meaningful for a git app that serves files from a RootDir.
	KeepOnlyBuild bool

	// UploadedBuild marks a served folder holding a build CI uploaded rather
	// than one made here (migration 0022), which a start must not rebuild over.
	UploadedBuild bool

	// ForwardPaths are request paths on this app's domains that go to the app
	// ForwardTo instead ("/api/*, /adm*"; a trailing * is a prefix), so a site
	// served as files can have a shared app answer its dynamic parts. Off while
	// ForwardTo is 0 (migration 0019).
	ForwardPaths string
	ForwardTo    int64

	DBMode string // "shared" = uses xdev-db; "" = dedicated / n/a (migration 0008)
	// DBName is the shared database the app uses when it is another app's
	// (migration 0020); "" = its own. See SharedDB in the apps package.
	DBName    string
	WPMode    string // "shared" = served by wp-host; "" = own container / n/a (migration 0009)
	CreatedAt string
	UpdatedAt string
}

// Kind is what xdev knows about an app type in one place, so a question like
// "does this type carry a database?" has one answer instead of a string
// comparison wherever it is asked.
type Kind struct {
	// UsesDB: the type carries a MariaDB, and can use the shared server instead.
	UsesDB bool
	// Secondary is the hostname prefix of the second web UI the type bundles
	// (rql.<domain> for Laravel, admin.<domain> for mail); "" = none.
	Secondary string
	// SecondaryLabel names that UI where its domain is shown.
	SecondaryLabel string
}

// Kinds lists the types with something to say; any other type is the zero Kind.
var Kinds = map[string]Kind{
	TypeLaravel:   {UsesDB: true, Secondary: "rql", SecondaryLabel: "rql"},
	TypeWordPress: {UsesDB: true},
	TypeMail:      {Secondary: "admin", SecondaryLabel: "Mail admin"},
}

// KindOf returns what xdev knows about appType.
func KindOf(appType string) Kind { return Kinds[appType] }

// IsLaravel, IsWordPress and IsMail name the types the code asks about most.
func (a App) IsLaravel() bool   { return a.Type == TypeLaravel }
func (a App) IsWordPress() bool { return a.Type == TypeWordPress }
func (a App) IsMail() bool      { return a.Type == TypeMail }

// IsHostProc reports whether the app runs on the host (static, go, or a binary
// run directly) rather than in a container.
func (a App) IsHostProc() bool {
	return a.Type == TypeStatic || a.Type == TypeGo || (a.Type == TypeBinary && a.ServeMode != ServeContainer)
}

// IsBinaryContainer reports whether the app is a binary run inside a busybox
// container: a container app whose code is the uploaded executable in app/.
func (a App) IsBinaryContainer() bool { return a.Type == TypeBinary && a.ServeMode == ServeContainer }

// IsExternalDir reports whether the app's files live in a directory the user
// pointed it at rather than one xdev created. Such a directory is never
// scaffolded into and never deleted with the app — xdev is a tenant there, not
// its owner.
func (a App) IsExternalDir() bool { return a.SourceDir != "" }

// IsGit reports whether the app's code comes from a repository xdev clones and
// keeps up to date, rather than files somebody puts there.
func (a App) IsGit() bool { return a.GitURL != "" }

// HasEndpoints reports whether this app publishes any /_xdev/ deploy endpoint,
// which is what decides whether Caddy routes those paths for its hostname.
func (a App) HasEndpoints() bool { return a.HookID != "" || a.PushTokenHash != "" }

// IsProxy reports whether the app is only a route to another server.
func (a App) IsProxy() bool { return a.Type == TypeProxy }

// IsCompose reports whether the app is a bring-your-own compose stack: xdev runs
// the file the user supplied instead of one it rendered from a template, so the
// compose file (and the _/.env beside it) is user content, not generated output.
func (a App) IsCompose() bool { return a.Type == TypeCompose }

// IsSharedWP reports whether the app is a shared-host WordPress site: a docroot
// served by the platform wp-host, with no container of its own (route-only
// lifecycle, like proxy apps).
func (a App) IsSharedWP() bool { return a.Type == TypeWordPress && a.WPMode == WPShared }

// CreateApp inserts an app and returns it with its assigned id.
func (s *Store) CreateApp(a App) (App, error) {
	res, err := s.db.Exec(
		// position is computed rather than passed: a new app belongs at the end
		// of its project's list, and working that out in the INSERT keeps it
		// correct without every caller having to know the column exists.
		`INSERT INTO apps (project_id, name, slug, type, runtime, status, subdomain,
		                   cpu_limit, mem_limit, port, compose_path,
		                   serve_mode, root_dir, build_cmd, start_cmd, upstream, db_mode, wp_mode,
		                   source_dir, git_url, git_ref, git_subdir, laravel_server, upstream_insecure,
		                   forward_paths, forward_to, db_name, position)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
		         (SELECT COALESCE(MAX(position), 0) + 1 FROM apps WHERE project_id = ?))`,
		a.ProjectID, a.Name, a.Slug, a.Type, a.Runtime, statusOr(a.Status),
		a.Domain, a.CPULimit, a.MemLimit, a.Port, a.ComposePath,
		a.ServeMode, a.RootDir, a.BuildCmd, a.StartCmd, a.Upstream, a.DBMode, a.WPMode,
		a.SourceDir, a.GitURL, a.GitRef, a.GitSubdir, a.LaravelServer, a.UpstreamInsecure,
		a.ForwardPaths, a.ForwardTo, a.DBName, a.ProjectID,
	)
	if err != nil {
		return App{}, err
	}
	id, _ := res.LastInsertId()
	return s.AppByID(id)
}

// AppByID looks up one app.
func (s *Store) AppByID(id int64) (App, error) {
	return s.scanApp(s.db.QueryRow(appSelect+` WHERE id = ?`, id))
}

// AppSlugExists reports whether a slug is taken within a project.
func (s *Store) AppSlugExists(projectID int64, slug string) bool {
	var x int
	err := s.db.QueryRow(`SELECT 1 FROM apps WHERE project_id = ? AND slug = ?`, projectID, slug).Scan(&x)
	return err == nil
}

// ListAppsByProject returns a project's apps in the order the project page
// shows them: the hand-arranged position first, falling back to id so the list
// is still deterministic when positions tie (two apps created before migration
// 0016 backfilled them, or a reorder that raced).
// AppsWithPorts lists the apps listening on a host port, in project and list
// order: the ones another app's paths can be sent to.
func (s *Store) AppsWithPorts() ([]App, error) {
	rows, err := s.db.Query(appSelect + ` WHERE port > 0 ORDER BY project_id, position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []App
	for rows.Next() {
		a, err := scanAppRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) ListAppsByProject(projectID int64) ([]App, error) {
	rows, err := s.db.Query(appSelect+` WHERE project_id = ? ORDER BY position ASC, id ASC`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []App
	for rows.Next() {
		a, err := scanAppRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// UpdateApp saves the columns an app's settings page can change. Identity is
// deliberately not among them: id, project, slug, type, runtime, db_mode and
// wp_mode name the app's containers, database and route shape, so changing one
// is a migration rather than an edit.
//
// source_dir is on the editable side even though it names a directory: a host
// app's files aren't generated, so re-pointing one only changes where its build
// and its served folder are read from. Nothing moves and nothing is deleted.
func (s *Store) UpdateApp(a App) error {
	_, err := s.db.Exec(
		`UPDATE apps SET name = ?, subdomain = ?, cpu_limit = ?, mem_limit = ?, port = ?,
		                 serve_mode = ?, root_dir = ?, build_cmd = ?, start_cmd = ?, upstream = ?,
		                 upstream_insecure = ?, source_dir = ?, git_url = ?, git_ref = ?, git_subdir = ?,
		                 forward_paths = ?, forward_to = ?, keep_only_build = ?, updated_at = datetime('now')
		 WHERE id = ?`,
		a.Name, a.Domain, a.CPULimit, a.MemLimit, a.Port,
		a.ServeMode, a.RootDir, a.BuildCmd, a.StartCmd, a.Upstream, a.UpstreamInsecure, a.SourceDir,
		a.GitURL, a.GitRef, a.GitSubdir, a.ForwardPaths, a.ForwardTo, a.KeepOnlyBuild, a.ID,
	)
	return err
}

// SetDB records an app moving to another database: its mode, and (shared
// mode) another app's database it uses ("" = its own). Kept apart from
// UpdateApp, which by design never touches db_mode: only the database switch,
// which also moves the data and the stack, may.
func (s *Store) SetDB(id int64, mode, name string) error {
	_, err := s.db.Exec(`UPDATE apps SET db_mode = ?, db_name = ?, updated_at = datetime('now') WHERE id = ?`, mode, name, id)
	return err
}

// SharedDBGuests returns the apps that use database db on the shared server
// as guests (db_name), so the owner's delete knows to keep it.
func (s *Store) SharedDBGuests(db string) ([]App, error) {
	rows, err := s.db.Query(appSelect+` WHERE db_name = ?`, db)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []App
	for rows.Next() {
		a, err := scanAppRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ErrStaleOrder reports that a submitted app order does not describe the
// project as it stands — the page that produced it has since gone out of date.
var ErrStaleOrder = errors.New("this list of apps no longer matches the project")

// SetAppOrder rewrites the positions of a project's apps to match ids, which
// must name exactly the apps in that project, once each.
//
// The whole list is required rather than a moved-app-and-target pair because
// the client already knows the final order, and sending it whole is the only
// version that cannot drift: a partial update has to reason about what the
// server currently holds, and two people dragging cards in the same project
// would interleave into an order neither of them chose.
//
// A mismatched list is rejected outright. Ignoring unknown ids would let a
// stale page — one open since before an app was added or deleted — save an
// order that silently drops the apps it never knew about.
func (s *Store) SetAppOrder(projectID int64, ids []int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT id FROM apps WHERE project_id = ?`, projectID)
	if err != nil {
		return err
	}
	current := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		current[id] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	if len(ids) != len(current) {
		return fmt.Errorf("%w: %d apps submitted, the project has %d", ErrStaleOrder, len(ids), len(current))
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if !current[id] {
			return fmt.Errorf("%w: app %d is not in this project", ErrStaleOrder, id)
		}
		if seen[id] {
			return fmt.Errorf("%w: app %d listed twice", ErrStaleOrder, id)
		}
		seen[id] = true
	}

	stmt, err := tx.Prepare(`UPDATE apps SET position = ? WHERE id = ? AND project_id = ?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	// Positions start at 1, leaving the column's 0 default to mean "never
	// ordered" rather than "ordered first".
	for i, id := range ids {
		if _, err := stmt.Exec(i+1, id, projectID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetAppStatus updates an app's lifecycle status and bumps updated_at.
func (s *Store) SetAppStatus(id int64, status string) error {
	_, err := s.db.Exec(
		`UPDATE apps SET status = ?, updated_at = datetime('now') WHERE id = ?`, status, id)
	return err
}

// SetAppPort repoints an app at a different host port. Used when a compose app's
// file is edited to publish somewhere else: the proxy route is rebuilt from
// apps.port, so the stored port has to follow the file.
func (s *Store) SetAppPort(id int64, port int) error {
	_, err := s.db.Exec(
		`UPDATE apps SET port = ?, updated_at = datetime('now') WHERE id = ?`, port, id)
	return err
}

// UsedPorts returns every non-zero host port currently assigned — app ports,
// secondary-service domain ports (e.g. Adminer), and the wp-host fpm port (a
// settings row, not an app) — so the allocator can avoid collisions even while
// the owning container is stopped.
func (s *Store) UsedPorts() ([]int, error) {
	rows, err := s.db.Query(
		`SELECT port FROM apps WHERE port > 0
		 UNION SELECT port FROM domains WHERE port > 0
		 UNION SELECT CAST(value AS INTEGER) FROM settings WHERE key = ? AND CAST(value AS INTEGER) > 0`,
		WPHostFPMPortKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ports []int
	for rows.Next() {
		var p int
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		ports = append(ports, p)
	}
	return ports, rows.Err()
}

// DeleteApp removes an app row.
func (s *Store) DeleteApp(id int64) error {
	_, err := s.db.Exec(`DELETE FROM apps WHERE id = ?`, id)
	return err
}

// ResumableStaticApps returns command-mode host apps (static, go) that were
// running when xdev last stopped — their host processes died with xdev and must
// be respawned on boot (unlike containers, which the engine keeps alive).
func (s *Store) ResumableStaticApps() ([]App, error) {
	rows, err := s.db.Query(appSelect+` WHERE type IN (?, ?, ?) AND serve_mode = ? AND status = ?`,
		TypeStatic, TypeGo, TypeBinary, ServeCommand, AppRunning)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []App
	for rows.Next() {
		a, err := scanAppRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SetDeployed records the commit an app is now built from. Written by a deploy
// (and by the first clone), separately from UpdateApp: it is observed state,
// not something the settings form can set.
func (s *Store) SetDeployed(id int64, sha string) error {
	_, err := s.db.Exec(
		`UPDATE apps SET deployed_sha = ?, deployed_at = datetime('now'),
		                 updated_at = datetime('now') WHERE id = ?`, sha, id)
	return err
}

// SetUploadedBuild records whether an app's served folder is an uploaded build.
func (s *Store) SetUploadedBuild(id int64, uploaded bool) error {
	_, err := s.db.Exec(`UPDATE apps SET uploaded_build = ? WHERE id = ?`, uploaded, id)
	return err
}

const appSelect = `SELECT id, project_id, name, slug, type, runtime, status, subdomain,
	cpu_limit, mem_limit, port, compose_path,
	serve_mode, root_dir, build_cmd, start_cmd, upstream, db_mode, wp_mode, source_dir,
	git_url, git_ref, git_subdir, deployed_sha, deployed_at,
	hook_id, hook_secret, push_token_hash, push_token_hint, skip_db_dump,
	laravel_server, upstream_insecure, forward_paths, forward_to, position, db_name, keep_only_build, uploaded_build, created_at, updated_at FROM apps`

func (s *Store) scanApp(row *sql.Row) (App, error) {
	var a App
	err := row.Scan(&a.ID, &a.ProjectID, &a.Name, &a.Slug, &a.Type, &a.Runtime,
		&a.Status, &a.Domain, &a.CPULimit, &a.MemLimit, &a.Port, &a.ComposePath,
		&a.ServeMode, &a.RootDir, &a.BuildCmd, &a.StartCmd, &a.Upstream, &a.DBMode, &a.WPMode,
		&a.SourceDir, &a.GitURL, &a.GitRef, &a.GitSubdir, &a.DeployedSHA, &a.DeployedAt,
		&a.HookID, &a.HookSecret, &a.PushTokenHash, &a.PushTokenHint, &a.SkipDBDump,
		&a.LaravelServer, &a.UpstreamInsecure, &a.ForwardPaths, &a.ForwardTo, &a.Position, &a.DBName, &a.KeepOnlyBuild, &a.UploadedBuild, &a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return App{}, ErrNotFound
	}
	return a, err
}

func scanAppRows(rows *sql.Rows) (App, error) {
	var a App
	err := rows.Scan(&a.ID, &a.ProjectID, &a.Name, &a.Slug, &a.Type, &a.Runtime,
		&a.Status, &a.Domain, &a.CPULimit, &a.MemLimit, &a.Port, &a.ComposePath,
		&a.ServeMode, &a.RootDir, &a.BuildCmd, &a.StartCmd, &a.Upstream, &a.DBMode, &a.WPMode,
		&a.SourceDir, &a.GitURL, &a.GitRef, &a.GitSubdir, &a.DeployedSHA, &a.DeployedAt,
		&a.HookID, &a.HookSecret, &a.PushTokenHash, &a.PushTokenHint, &a.SkipDBDump,
		&a.LaravelServer, &a.UpstreamInsecure, &a.ForwardPaths, &a.ForwardTo, &a.Position, &a.DBName, &a.KeepOnlyBuild, &a.UploadedBuild, &a.CreatedAt, &a.UpdatedAt)
	return a, err
}

func statusOr(s string) string {
	if s == "" {
		return AppStopped
	}
	return s
}

// Mail servers a mail app can run. Chosen once, when the app is created: each
// stamps its data store with its edition, and neither opens the other's.
const (
	MailRML      = "rml"      // RML: Stalwart built from its open-source code only (default)
	MailStalwart = "stalwart" // Stalwart's official image (open-source plus Enterprise code, unlicensed)
)

// MailServerOr resolves a form value to a mail server, "" (or anything else)
// meaning RML.
func MailServerOr(v string) string {
	if v == MailStalwart {
		return MailStalwart
	}
	return MailRML
}
