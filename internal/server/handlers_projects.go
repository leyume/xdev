package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"xdev/internal/apps"
	"xdev/internal/platform"
	"xdev/internal/projects"
	"xdev/internal/store"
	"xdev/internal/templates"
)

// maxComposeDomains is how many domains (and so allocated host ports) a compose
// app may ask for, handed to the add-app form so the input's max and the
// server's check are the same number. Aliased here because the project handler
// keeps its app list in a variable named `apps`, shadowing the package.
const maxComposeDomains = apps.MaxComposeSlots

// handleProjectNewForm shows the create-project form, pre-filling the base
// domain from the optional default_base_domain setting (set by the installer).
func (s *Server) handleProjectNewForm(w http.ResponseWriter, r *http.Request) {
	base, _ := s.store.GetSetting("default_base_domain")
	s.render(w, r, "project_new", viewData{
		"Title":      "New project · xdev",
		"BaseDomain": base,
	})
}

// handleProjectCreate creates a project (dir + network + row) and redirects to
// its detail page. On error it re-renders the form with the entered values.
func (s *Server) handleProjectCreate(w http.ResponseWriter, r *http.Request) {
	name := r.FormValue("name")
	environment := r.FormValue("environment")
	baseDomain := r.FormValue("base_domain")

	proj, err := s.projects.Create(name, baseDomain, environment)
	if err != nil {
		s.render(w, r, "project_new", viewData{
			"Title":       "New project · xdev",
			"Error":       err.Error(),
			"Name":        name,
			"BaseDomain":  baseDomain,
			"Environment": environment,
		})
		return
	}
	s.store.AddEvent(proj.ID, 0, "info", "Created project "+proj.Name)
	http.Redirect(w, r, "/projects/"+proj.Slug, http.StatusSeeOther)
}

// dnsZones is what the hosts banner offers to set up when local DNS is on.
func dnsZones(r *platform.Reconciler, missing []string) []string {
	if r == nil || len(missing) == 0 || !r.DNSEnabled() {
		return nil
	}
	return r.Zones(missing)
}

// handleProjectDetail shows a project's apps and the new-app form.
func (s *Server) handleProjectDetail(w http.ResponseWriter, r *http.Request) {
	proj, err := s.store.ProjectBySlug(r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	apps, err := s.store.ListAppsByProject(proj.ID)
	if err != nil {
		http.Error(w, "could not load apps", http.StatusInternalServerError)
		return
	}
	// Secondary-service hostnames per app: one labelled link for the types that
	// ship a single extra UI (Adminer, the mail console), and the full list for
	// compose apps, which can route a hostname per published port.
	adminerDomains := map[int64]string{}
	serviceDomains := map[int64][]store.ServiceDomain{}
	// The app's *other* hostnames — an app can be given several (a www. form, a
	// country domain) and they all serve the same thing. a.Domain is the first of
	// them and is already shown as the app's address, so only the rest go here.
	extraHosts := map[int64][]string{}
	// A mail app's card lists its hostnames by what answers there: the admin
	// console first, then each webmail that is on (see mailHostRows).
	mailRows := map[int64][]hostRow{}
	railHosts := map[int64]string{}
	for _, a := range apps {
		if hs, err := s.store.AppHostnames(a.ID); err == nil && len(hs) > 1 {
			extraHosts[a.ID] = hs[1:]
		}
		if a.IsCompose() {
			// Compose apps get the full list instead: their extra routes are the
			// user's own ports, not a bundled Adminer/admin console.
			if list, err := s.store.AppServiceDomains(a.ID); err == nil && len(list) > 0 {
				serviceDomains[a.ID] = list
			}
			continue
		}
		if h := s.store.AppServiceDomain(a.ID); h != "" {
			adminerDomains[a.ID] = h
		}
		if a.IsMail() {
			w := s.apps.WebmailState(a)
			own := []string{}
			if a.Domain != "" {
				own = append(own, a.Domain)
			}
			own = append(own, extraHosts[a.ID]...)
			mailRows[a.ID] = mailHostRows(adminerDomains[a.ID], own, w)
			railHosts[a.ID] = w.RailHost
		}
	}
	// Local domains that aren't *.localhost need a hosts-file entry to resolve;
	// collect them (primary + secondary services like Adminer) so the page can
	// show the exact lines to add.
	var candidates []string
	addCandidate := func(h string) {
		if h != "" && !strings.HasSuffix(h, ".localhost") {
			candidates = append(candidates, h)
		}
	}
	if s.proxyEnabled() && proj.Environment == "local" {
		for _, a := range apps {
			addCandidate(a.Domain)
			for _, h := range extraHosts[a.ID] {
				addCandidate(h)
			}
			addCandidate(adminerDomains[a.ID])
			addCandidate(railHosts[a.ID])
			for _, d := range serviceDomains[a.ID] {
				addCandidate(d.Host)
			}
		}
	}
	// Only nag about hostnames actually missing from the hosts file, so the
	// banner disappears once they're added.
	var needsHosts []string
	if len(candidates) > 0 {
		needsHosts = s.reconciler.MissingHosts(candidates)
	}
	running := 0
	for _, a := range apps {
		if a.Status == store.AppRunning {
			running++
		}
	}
	activity, _ := s.store.ListEventsByProject(proj.ID, 6) // 5 shown; a 6th means "See all"
	// Where each app is actually reachable, worked out once here rather than
	// reassembled from domain + proxy state + port in the template. On a
	// domainless install these are the only addresses there are.
	reach := s.reach()
	addresses := make(map[int64]string, len(apps))
	portURLs := make(map[int64]string, len(apps))
	for _, a := range apps {
		addresses[a.ID] = reach.Address(a)
		portURLs[a.ID] = reach.PortAddress(a.Port)
	}
	s.render(w, r, "project", viewData{
		"Title":          proj.Name + " · xdev",
		"Project":        proj,
		"Apps":           apps,
		"AppsRunning":    running,
		"Activity":       activity,
		"AdminerDomains": adminerDomains,
		"MailRows":       mailRows,
		"ServiceDomains": serviceDomains,
		"ExtraHosts":     extraHosts,
		"Catalog":        templates.Catalog(),
		"MaxDomains":     maxComposeDomains,
		"Error":          r.URL.Query().Get("error"),
		"ProxyEnabled":   s.proxyEnabled(),
		"HTTPSPort":      s.httpsPort,
		"Addresses":      addresses,
		"PortURLs":       portURLs,
		"PortOnly":       reach.PortOnly(),
		"PublicHost":     reach.Host(),
		"NeedsHosts":     needsHosts,
		// macOS with xdev's DNS: the one-time fix is a resolver file per project
		// domain, which also covers every app added to it later.
		"DNSZones":    dnsZones(s.reconciler, needsHosts),
		"TrustHint":   s.trustHint(),
		"HostsMsg":    r.URL.Query().Get("hosts_msg"),
		"ForwardApps": s.forwardApps(store.App{}), // every app with a port: a new one has no id to leave out
	})
}

// handleProjectRename changes a project's display name.
//
// The slug stays put, so the URL this redirects back to is the one it came
// from: renaming is a label change, not a move of the directory, network and
// containers the slug names.
func (s *Server) handleProjectRename(w http.ResponseWriter, r *http.Request) {
	proj, err := s.store.ProjectBySlug(r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	target := "/projects/" + proj.Slug
	was := proj.Name

	renamed, err := s.projects.Rename(proj.ID, r.FormValue("name"))
	if err != nil {
		if wantsJSON(r) {
			http.Error(w, firstLine(err.Error()), http.StatusBadRequest)
			return
		}
		redirectWithError(w, r, target, err)
		return
	}
	if renamed.Name != was {
		s.store.AddEvent(proj.ID, 0, "info", "Renamed project "+was+" to "+renamed.Name)
	}
	if wantsJSON(r) {
		writeJSON(w, map[string]string{"name": renamed.Name})
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// handleAppOrder saves the order the project page's cards were dragged into.
//
// The client posts the whole list, form-encoded as repeated `id` fields — not
// JSON, because the CSRF middleware reads its token with r.FormValue and a JSON
// body has no form for it to read.
func (s *Server) handleAppOrder(w http.ResponseWriter, r *http.Request) {
	proj, err := s.store.ProjectBySlug(r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// The CSRF middleware has already parsed the form, but a direct caller (a
	// test) has not — and an unparsed form silently reads as an empty list,
	// which SetAppOrder would reject as stale rather than as malformed.
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	raw := r.Form["id"]
	ids := make([]int64, 0, len(raw))
	for _, v := range raw {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			http.Error(w, "bad app id", http.StatusBadRequest)
			return
		}
		ids = append(ids, id)
	}

	if err := s.store.SetAppOrder(proj.ID, ids); err != nil {
		// A stale list is the page's fault, not the server's, and the fix is to
		// reload rather than retry — so it gets a 409 the client can act on.
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrStaleOrder) {
			status = http.StatusConflict
		}
		if wantsJSON(r) {
			http.Error(w, firstLine(err.Error()), status)
			return
		}
		redirectWithError(w, r, "/projects/"+proj.Slug, err)
		return
	}
	// No event log entry: reordering cards changes nothing about what is
	// deployed, and one line per drag would bury the activity feed.
	if wantsJSON(r) {
		writeJSON(w, map[string]string{"status": "ok"})
		return
	}
	http.Redirect(w, r, "/projects/"+proj.Slug, http.StatusSeeOther)
}

// handleProjectDelete tears down every app in the project, then the project.
func (s *Server) handleProjectDelete(w http.ResponseWriter, r *http.Request) {
	proj, err := s.store.ProjectBySlug(r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	apps, _ := s.store.ListAppsByProject(proj.ID)
	for _, a := range apps {
		_ = s.apps.Delete(a.ID, s.backupsRoot())
	}
	name := proj.Name
	if err := s.projects.Delete(proj.ID); err != nil {
		http.Error(w, "could not delete project: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.store.AddEvent(0, 0, "warn", "Deleted project "+name)
	s.reconcile()
	http.Redirect(w, r, "/projects", http.StatusSeeOther)
}

// handleProjectSettings changes a project's base domain and environment.
//
// It reconciles afterwards. The environment decides how every one of the
// project's hostnames is certificated, so the change means nothing until the
// proxy has been told — and a project switched to prod whose routes still use
// an internally-issued certificate is exactly the confusing half-state the
// switch is supposed to resolve.
func (s *Server) handleProjectSettings(w http.ResponseWriter, r *http.Request) {
	proj, err := s.store.ProjectBySlug(r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	target := "/projects/" + proj.Slug
	wasDomain, wasEnv := proj.BaseDomain, proj.Environment

	updated, err := s.projects.Configure(proj.ID, r.FormValue("base_domain"), r.FormValue("environment"))
	if err != nil {
		if wantsJSON(r) {
			http.Error(w, firstLine(err.Error()), http.StatusBadRequest)
			return
		}
		redirectWithError(w, r, target, err)
		return
	}
	// One event per thing that actually moved, and nothing at all when the form
	// was submitted unchanged — the activity feed is for changes.
	if updated.BaseDomain != wasDomain {
		switch {
		case updated.BaseDomain == "":
			s.store.AddEvent(proj.ID, 0, "warn", "Removed the base domain of "+proj.Name+" (was "+wasDomain+") — new apps get no hostname unless given one")
		case wasDomain == "":
			s.store.AddEvent(proj.ID, 0, "info", "Set the base domain of "+proj.Name+" to "+updated.BaseDomain)
		default:
			s.store.AddEvent(proj.ID, 0, "info", "Changed the base domain of "+proj.Name+" from "+wasDomain+" to "+updated.BaseDomain)
		}
	}
	if updated.Environment != wasEnv {
		s.store.AddEvent(proj.ID, 0, "warn", "Switched "+proj.Name+" from "+wasEnv+" to "+updated.Environment+" — its domains now use "+certSource(updated.Environment)+" certificates")
	}
	s.reconcile()
	if wantsJSON(r) {
		writeJSON(w, map[string]string{"base_domain": updated.BaseDomain, "environment": updated.Environment})
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// certSource names where an environment's certificates come from, for the
// activity entry — the practical difference between the two settings.
func certSource(environment string) string {
	if environment == projects.EnvProd {
		return "Let's Encrypt"
	}
	return "locally-issued"
}

// handleProjectOrder saves the arrangement of the project cards on the
// overview. Same shape as handleAppOrder: the whole list, or nothing.
func (s *Server) handleProjectOrder(w http.ResponseWriter, r *http.Request) {
	// The CSRF middleware has already parsed the form, but a direct caller (a
	// test) has not — and an unparsed form silently reads as an empty list,
	// which SetProjectOrder would reject as stale rather than as malformed.
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	raw := r.Form["id"]
	ids := make([]int64, 0, len(raw))
	for _, v := range raw {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			http.Error(w, "bad project id", http.StatusBadRequest)
			return
		}
		ids = append(ids, id)
	}

	if err := s.store.SetProjectOrder(ids); err != nil {
		// A stale list is the page's fault, not the server's, and the fix is to
		// reload rather than retry — so it gets a 409 the client can act on.
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrStaleProjectOrder) {
			status = http.StatusConflict
		}
		if wantsJSON(r) {
			http.Error(w, firstLine(err.Error()), status)
			return
		}
		redirectWithError(w, r, "/projects", err)
		return
	}
	// No event log entry: rearranging cards changes nothing about what is
	// deployed, and one line per drag would bury the activity feed.
	if wantsJSON(r) {
		writeJSON(w, map[string]string{"status": "ok"})
		return
	}
	http.Redirect(w, r, "/projects", http.StatusSeeOther)
}

// handleAppCreate adds an app to a project and starts it.
func (s *Server) handleAppCreate(w http.ResponseWriter, r *http.Request) {
	proj, err := s.store.ProjectBySlug(r.PathValue("slug"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// An optional backup archive makes this a multipart submit; FormValue still
	// reads the text fields either way.
	archive, closeArchive, err := uploadedArchive(r)
	if err != nil {
		rejectCreate(w, r, "/projects/"+proj.Slug, err)
		return
	}
	defer closeArchive()

	// A static app can be created from a .zip / .tar.gz of the user's code
	// instead of a scaffold, a folder on the host, or a repository.
	code, closeCode, err := uploadedCode(r)
	if err != nil {
		rejectCreate(w, r, "/projects/"+proj.Slug, err)
		return
	}
	defer closeCode()

	// Compose apps bring their own file (uploaded or pasted); other types ignore it.
	composeFile, err := suppliedComposeFile(r)
	if err != nil {
		rejectCreate(w, r, "/projects/"+proj.Slug, err)
		return
	}

	cpu, _ := strconv.ParseFloat(r.FormValue("cpu_cores"), 64)
	memMB, _ := strconv.ParseInt(r.FormValue("memory_mb"), 10, 64)
	var memBytes int64
	if memMB > 0 {
		memBytes = memMB * 1024 * 1024
	}

	// Blank lets xdev pick the port; anything else must be a number, and is
	// checked for being free by the create itself.
	var port int
	if raw := strings.TrimSpace(r.FormValue("port")); raw != "" {
		if port, err = strconv.Atoi(raw); err != nil {
			rejectCreate(w, r, "/projects/"+proj.Slug, fmt.Errorf("port %q is not a number", raw))
			return
		}
	}

	forwardTo, _ := strconv.ParseInt(r.FormValue("forward_to"), 10, 64)
	joinApp, _ := strconv.ParseInt(r.FormValue("join_app"), 10, 64)
	// A binary app's database is one choice ("app:<id>" = another app's
	// shared one); the other types keep their plain db_mode values.
	dbMode, dbFrom, dbURL := r.FormValue("db_mode"), int64(0), ""
	if r.FormValue("type") == store.TypeBinary {
		t := apps.ParseDBChoice(dbMode, r.FormValue("db_url"))
		dbMode, dbFrom, dbURL = t.Mode, t.From, t.URL
	}
	opts := apps.CreateOpts{
		Name:             r.FormValue("name"),
		Type:             r.FormValue("type"),
		Domain:           r.FormValue("domain"),
		CPULimit:         cpu,
		MemLimit:         memBytes,
		Port:             port,
		ServeMode:        r.FormValue("serve_mode"),
		RootDir:          r.FormValue("root_dir"),
		SourceDir:        r.FormValue("source_dir"),
		Git:              gitOptsFrom(r),
		BuildCmd:         r.FormValue("build_cmd"),
		StartCmd:         r.FormValue("start_cmd"),
		Upstream:         r.FormValue("upstream"),
		UpstreamInsecure: r.FormValue("upstream_insecure") == "1",
		ForwardPaths:     strings.TrimSpace(r.FormValue("forward_paths")),
		ForwardTo:        forwardTo,
		ComposeFile:      composeFile,
		ExtraDomains:     extraDomains(r),
		AdminerDomain:    r.FormValue("adminer_domain"),
		NoAdminer:        r.FormValue("adminer") == "0",
		DBMode:           dbMode,
		DBFrom:           dbFrom,
		DBURL:            dbURL,
		WPMode:           r.FormValue("wp_mode"),
		LaravelServer:    r.FormValue("laravel_server"),
		MailServer:       r.FormValue("mail_server"),
		Archive:          archive,
		Upload:           code,
		JoinApp:          joinApp,
	}
	target := "/projects/" + proj.Slug

	// The dialog asked for JSON, so it can render progress: run the create in
	// the background and hand back a job id to poll. Cloning a repository and
	// running composer takes minutes, which is far too long to hold a request
	// open and much too long to show nothing.
	//
	// A native submit (no JS) keeps the old synchronous path — it has nowhere to
	// put progress, and a redirect at the end is the whole interaction.
	if wantsJSON(r) {
		// The multipart files die with the request and the goroutine outlives
		// it, so anything uploaded is spooled to a temp file first — otherwise
		// the create reads a closed file. The job owns the spool and removes it
		// when it finishes; cleaning up here would close it while the create is
		// still reading, which is the same bug one line later.
		var spools []func()
		cleanup := func() {
			for _, done := range spools {
				done()
			}
		}
		for _, up := range []struct {
			src io.Reader
			dst *io.Reader
		}{{archive, &opts.Archive}, {code, &opts.Upload}} {
			if up.src == nil {
				continue
			}
			spooled, done, err := spoolArchive(up.src)
			if err != nil {
				cleanup()
				writeJSONError(w, err, http.StatusBadRequest)
				return
			}
			*up.dst = spooled
			spools = append(spools, done)
		}
		id, j := s.jobs.start()
		go s.runCreateJob(j, proj, opts, target, cleanup)
		writeJSON(w, map[string]string{"job": id})
		return
	}

	app, err := s.apps.Create(proj.ID, opts)
	if err != nil {
		// The add-app dialog posts with Accept: application/json so a rejected
		// form can be answered in place — the modal stays open, holding the
		// pasted compose file and every field, and shows the message. A native
		// submit still gets the redirect + banner.
		redirectWithError(w, r, target, err)
		return
	}
	s.store.AddEvent(proj.ID, app.ID, "info", "Created "+app.Type+" app "+app.Name)
	s.reconcile()
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// runCreateJob performs a create in the background, reporting each step into the
// job the dialog is polling. It owns the whole outcome: the job is the only
// thing left to tell anyone what happened.
func (s *Server) runCreateJob(j *job, proj store.Project, opts apps.CreateOpts, target string, cleanup func()) {
	if cleanup != nil {
		defer cleanup()
	}
	opts.Progress = func(step, out string) { j.step(step, out) }

	app, err := s.apps.Create(proj.ID, opts)
	if err != nil {
		j.finish(err.Error(), "")
		return
	}
	s.store.AddEvent(proj.ID, app.ID, "info", "Created "+app.Type+" app "+app.Name)
	s.reconcile()
	j.finish("", target)
}

// spoolArchive copies an uploaded archive somewhere that outlives the request,
// so a background create can still read it. No extension: the file may be a
// backup .tar.gz or a .zip of somebody's code, and nothing downstream decides
// which from the name.
func spoolArchive(src io.Reader) (io.Reader, func(), error) {
	f, err := os.CreateTemp("", "xdev-upload-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { f.Close(); os.Remove(f.Name()) }
	if _, err := io.Copy(f, src); err != nil {
		cleanup()
		return nil, nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, nil, err
	}
	return f, cleanup, nil
}

// extraDomains collects the hostnames for a compose app's domains 2..N. The
// add-app form emits one `extra_domain` field per row after the first, in the
// order shown, and that order is the ${PORT_n} numbering — so they are passed
// through as-is, blanks included, for the apps service to reject by slot.
func extraDomains(r *http.Request) []string {
	vals := r.Form["extra_domain"]
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		out = append(out, strings.TrimSpace(v))
	}
	return out
}

// handleAppStart / Stop act on one app and return to its project page.
func (s *Server) handleAppStart(w http.ResponseWriter, r *http.Request) {
	s.appAction(w, r, "Started", s.apps.Start)
}

// handleAppPort moves an app that runs its own process to another host port
// (blank = let xdev pick) and starts it there: the way out when its port is
// held by something outside xdev.
func (s *Server) handleAppPort(w http.ResponseWriter, r *http.Request) {
	s.appAction(w, r, "Started", func(id int64) error {
		port, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("port")))
		if _, err := s.apps.MovePort(id, port); err != nil {
			return err
		}
		return s.apps.Start(id)
	})
}

// writePortConflict answers an in-place start that hit a busy port with what
// the port pop-up needs: which port, and a free one to offer instead.
func (s *Server) writePortConflict(w http.ResponseWriter, app store.App, port int, err error, retry bool) {
	suggest, _ := s.apps.FreePort()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": clampError(err.Error()), "port": port, "suggest": suggest,
		"app": app.ID, "name": app.Name, "retry": retry, "holder": apps.PortHolder(port),
	})
}

// handleAppRestart stops and starts an app — what used to take a Stop, a
// wait, and a Start (or a settings save with nothing changed).
func (s *Server) handleAppRestart(w http.ResponseWriter, r *http.Request) {
	s.appAction(w, r, "Restarted", func(id int64) error {
		_ = s.apps.Stop(id)
		return s.apps.Start(id)
	})
}

// appActionJob runs a start, stop or restart in the background and answers 202
// with the job to poll; the job's result is the app's status when it is done.
func (s *Server) appActionJob(w http.ResponseWriter, app store.App, proj store.Project, verb string, fn func(int64) error) {
	jid, j := s.jobs.start()
	doing := map[string]string{"Started": "starting", "Stopped": "stopping", "Restarted": "starting"}[verb]
	j.step(strings.ToUpper(doing[:1])+doing[1:]+" "+app.Name, "")
	go func() {
		err := fn(app.ID)
		s.reconcile()
		if err != nil {
			s.store.AddEvent(proj.ID, app.ID, "warn", verb+" app "+app.Name+" failed: "+firstLine(err.Error()))
			j.mu.Lock()
			j.result = store.AppError
			j.mu.Unlock()
			j.finish(clampError(err.Error()), "")
			return
		}
		s.store.AddEvent(proj.ID, app.ID, "info", verb+" app "+app.Name)
		status := store.AppStopped
		if fresh, err := s.store.AppByID(app.ID); err == nil {
			status = fresh.Status
		}
		j.step(strings.ToUpper(doing[:1])+doing[1:]+" "+app.Name, "done")
		j.mu.Lock()
		j.result = status
		j.mu.Unlock()
		j.finish("", "")
	}()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": doing, "job": jid})
}

func (s *Server) handleAppStop(w http.ResponseWriter, r *http.Request) {
	s.appAction(w, r, "Stopped", s.apps.Stop)
}

// handleAppDelete removes an app (dumping its shared database into the backups
// dir first, if it has one) and returns to its project page.
func (s *Server) handleAppDelete(w http.ResponseWriter, r *http.Request) {
	s.appAction(w, r, "Deleted", func(id int64) error { return s.apps.Delete(id, s.backupsRoot()) })
}

// appAction is the shared plumbing for per-app POST actions: parse the id,
// resolve the project (for the redirect target), run fn, log an event, and
// redirect back. An empty verb skips the audit-log entry.
func (s *Server) appAction(w http.ResponseWriter, r *http.Request, verb string, fn func(int64) error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad app id", http.StatusBadRequest)
		return
	}
	app, err := s.store.AppByID(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	proj, err := s.store.ProjectByID(app.ProjectID)
	if err != nil {
		http.Error(w, "project not found", http.StatusInternalServerError)
		return
	}
	target := "/projects/" + proj.Slug
	asJSON := wantsJSON(r)
	// A container app's start can pull images and build for minutes: answer at
	// once with a job the page polls, showing the app as starting meanwhile,
	// instead of holding the request (and the button's spinner) open. Host apps
	// start in a moment and stay in-request, which keeps the busy-port pop-up.
	if asJSON && !app.IsHostProc() && (verb == "Started" || verb == "Stopped" || verb == "Restarted") {
		s.appActionJob(w, app, proj, verb, fn)
		return
	}
	if err := fn(id); err != nil {
		// A busy port, or any refusal of the port typed into the port pop-up,
		// goes back to that pop-up rather than to an error page.
		var busy *apps.PortInUseError
		retry := strings.HasSuffix(r.URL.Path, "/port")
		if asJSON && (retry || errors.As(err, &busy)) {
			port := app.Port
			if busy != nil {
				port = busy.Port
			}
			s.writePortConflict(w, app, port, err, retry)
			return
		}
		if asJSON {
			// Non-2xx so the client falls back to a native submit and lands on
			// the server-rendered error banner.
			http.Error(w, firstLine(err.Error()), http.StatusInternalServerError)
			return
		}
		redirectWithError(w, r, target, err)
		return
	}
	if verb != "" {
		// After a delete the app row is gone, so don't reference its id (FK).
		aid := app.ID
		if verb == "Deleted" {
			aid = 0
		}
		s.store.AddEvent(proj.ID, aid, "info", verb+" app "+app.Name)
	}
	s.reconcile()
	if asJSON {
		status := "deleted"
		if verb != "Deleted" {
			if fresh, err := s.store.AppByID(id); err == nil {
				status = fresh.Status
			}
		}
		writeJSON(w, map[string]string{"status": status})
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// wantsJSON reports whether the caller (our fetch-based UI) wants an in-place
// JSON reply instead of the classic POST-redirect page reload.
func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

// writeJSONError answers a failed in-place POST. Unlike the redirect path this
// keeps the whole message: it lands in a panel that can wrap and scroll, and a
// compose failure's detail is the useful part.
func writeJSONError(w http.ResponseWriter, err error, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": clampError(err.Error())})
}

// clampError bounds an error before it is shown: `compose up` can fail with
// screens of engine output, and the dialog wants a message, not a log.
func clampError(msg string) string {
	const maxLines, maxBytes = 12, 4000
	if len(msg) > maxBytes {
		msg = msg[:maxBytes] + "\n…"
	}
	if lines := strings.SplitN(msg, "\n", maxLines+1); len(lines) > maxLines {
		msg = strings.Join(lines[:maxLines], "\n") + "\n…"
	}
	return msg
}

// redirectWithError redirects to target with a short ?error= message. Compose
// failures can be long; keep the surfaced message to the first line.
// rejectCreate answers a create that was refused before anything was made. The
// dialog asked for JSON, so it gets JSON and stays open holding everything that
// was typed; a native submit still gets the redirect and its banner. Retyping a
// pasted compose file because the wrong archive was picked is exactly the kind
// of thing that makes people give up.
func rejectCreate(w http.ResponseWriter, r *http.Request, target string, err error) {
	if wantsJSON(r) {
		writeJSONError(w, err, http.StatusBadRequest)
		return
	}
	redirectWithError(w, r, target, err)
}

func redirectWithError(w http.ResponseWriter, r *http.Request, target string, err error) {
	msg := firstLine(err.Error())
	http.Redirect(w, r, target+"?error="+url.QueryEscape(msg), http.StatusSeeOther)
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// hostRow is one labelled line of hostnames on an app card.
type hostRow struct {
	Label string
	Hosts []string
}

// mailHostRows lists where a mail app answers: the admin console, then each
// webmail that is on — SnappyMail on the app's own hostnames, Rail on its own
// (and on the app's too while SnappyMail is off). A mail app whose compose file
// can't be read shows its own hostnames as plain "Webmail".
func mailHostRows(admin string, own []string, w apps.Webmail) []hostRow {
	var rows []hostRow
	if admin != "" {
		rows = append(rows, hostRow{"Mail admin", []string{admin}})
	}
	if w.Snappy {
		rows = append(rows, hostRow{"SnappyMail", own})
	}
	if w.Rail {
		var hs []string
		if w.RailHost != "" {
			hs = append(hs, w.RailHost)
		}
		if !w.Snappy {
			hs = append(hs, own...)
		}
		rows = append(rows, hostRow{"Rail", hs})
	}
	if !w.Snappy && !w.Rail && len(own) > 0 {
		rows = append(rows, hostRow{"Webmail", own})
	}
	return rows
}
