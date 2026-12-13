package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"xdev/internal/apps"
	"xdev/internal/store"
)

// deployViewData is a settings page with a history to clear: one finished
// deploy and one still running.
func deployViewData() viewData {
	return viewData{
		"Deploys": []store.Deployment{
			{ID: 7, AppID: 1, Trigger: store.DeployWebhook, Status: store.DeployOK,
				Message: "deployed abc1234", CreatedAt: "2026-08-15 14:02",
				Log: "$ composer install\n86 installs\n$ php artisan migrate --force\nnothing to migrate"},
			{ID: 8, AppID: 1, Trigger: store.DeployManual, Status: store.DeployRunning,
				CreatedAt: "2026-08-15 14:40"},
		},
		"Deploying": true,
	}
}

// A deploy history is read by date: which build ran at 14:02, and what it said.
// Twenty past builds should cost twenty lines, not twenty walls of output — so
// each one is a collapsed entry headed by when it ran.
func TestDeployHistoryCollapsesPerDeploy(t *testing.T) {
	out := renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, deployViewData())

	rows := regexp.MustCompile(`<details class="deploy-row" data-deploy="(\d+)"([^>]*)>`).FindAllStringSubmatch(out, -1)
	if len(rows) != 2 {
		t.Fatalf("found %d collapsible deploy entries, want 2 — each deploy should be its own <details>", len(rows))
	}

	byID := map[string]string{}
	for _, m := range rows {
		byID[m[1]] = m[2]
	}
	// The finished one is closed: it is history, and the date line is the handle.
	if strings.Contains(byID["7"], "open") {
		t.Errorf("the finished deploy starts expanded (%q) — the point is that old builds stay collapsed", byID["7"])
	}
	// The running one is open: it was just triggered, and hiding a build in
	// progress behind a click is the opposite of watching it.
	if !strings.Contains(byID["8"], "open") {
		t.Errorf("the running deploy starts collapsed (%q) — a build in flight should be on screen", byID["8"])
	}
	if !strings.Contains(byID["8"], `data-running="1"`) {
		t.Error("the running deploy has no data-running marker, so the page cannot know to keep polling")
	}

	// The date is in the summary, which is what you read when everything is shut.
	if !regexp.MustCompile(`(?s)<summary class="deploy-head">.*?2026-08-15 14:02.*?</summary>`).MatchString(out) {
		t.Error("the collapsed handle does not carry the deploy's date")
	}
	// Steps keep their own identity so an expanded one can be restored after a poll.
	if !strings.Contains(out, `data-step="0"`) {
		t.Error("deploy steps are not individually identified (data-step), so the poll cannot restore them")
	}
}

// Polling replaces the whole list, and a replaced element is a new element with
// default state. Without explicitly putting the expanded ones back, opening a
// build's output while it runs closes it again within three seconds — exactly
// when the output is the thing you are trying to read.
func TestDeployPollRestoresExpandedEntries(t *testing.T) {
	out := renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, deployViewData())
	for _, want := range []string{"openKeys()", "restore(keys)", "details[open]"} {
		if !strings.Contains(out, want) {
			t.Errorf("the deploy poll does not preserve open panels: missing %q", want)
		}
	}
	// The order matters: read the open set before the innerHTML swap, not after.
	keys := strings.Index(out, "const keys = this.openKeys()")
	swap := strings.Index(out, "this.$refs.list.innerHTML = html")
	if keys < 0 || swap < 0 || keys > swap {
		t.Error("open panels are read after the list is replaced, which is too late to record them")
	}
}

// Every log surface xdev owns can be emptied from the page that shows it.
func TestClearButtonsExist(t *testing.T) {
	settings := renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, deployViewData())
	if !strings.Contains(settings, `action="/apps/1/deploys/clear"`) {
		t.Error("the Deploys card has no Clear button")
	}

	// A host app's log file is xdev's own, so it can be cleared.
	hostApp := store.App{ID: 2, Name: "site", Slug: "site", Type: "static", Status: store.AppRunning}
	out := renderNamed(t, "app_logs", viewData{
		"Title": "logs", "App": hostApp,
		"Project":  store.Project{Name: "Demo", Slug: "demo"},
		"Logs":     "hello",
		"CanClear": true,
	})
	if !strings.Contains(out, `action="/apps/2/logs/clear"`) {
		t.Error("a host app's logs page has no Clear button")
	}

	// A container app's output belongs to the engine. Better no button than one
	// that exists only to fail.
	out = renderNamed(t, "app_logs", viewData{
		"Title": "logs", "App": gitApp(),
		"Project":  store.Project{Name: "Demo", Slug: "demo"},
		"Logs":     "hello",
		"CanClear": false,
	})
	if strings.Contains(out, "/logs/clear") {
		t.Error("a container app offers a Clear button for logs xdev does not own")
	}
}

// The activity log clears in two scopes from two places, through one handler:
// the project page sends its project id, the all-projects page sends none.
func TestActivityClearIsScoped(t *testing.T) {
	events := renderNamed(t, "events", viewData{
		"Title": "Activity", "Events": []activityRow{{Activity: store.Activity{TS: "2026-08-15", Level: "info", Message: "did a thing"}}},
	})
	if !strings.Contains(events, `action="/events/clear"`) {
		t.Fatal("the Activity page has no Clear button")
	}
	if strings.Contains(events, `name="project_id"`) {
		t.Error("the all-projects Activity page scopes its clear to a project, so rows with no project would survive")
	}

	proj := renderProjectWith(t, nil, viewData{
		"Activity": []store.Event{{TS: "2026-08-15", Level: "info", Message: "started web"}},
	})
	if !strings.Contains(proj, `action="/events/clear"`) {
		t.Fatal("the project page has no Clear button for its activity")
	}
	if !regexp.MustCompile(`(?s)action="/events/clear".*?name="project_id"`).MatchString(proj) {
		t.Error("the project page's clear does not carry a project id, so it would empty every project's log")
	}
}

// An empty log has no Clear button: a control that can only do nothing should
// not be there to be aimed at.
func TestClearIsHiddenWithNothingToClear(t *testing.T) {
	out := renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, viewData{
		"Deploy": gitViewData()["Deploy"],
	})
	if strings.Contains(out, "/deploys/clear") {
		t.Error("Clear is offered on an app with no deploy history")
	}
	events := renderNamed(t, "events", viewData{"Title": "Activity"})
	if strings.Contains(events, "/events/clear") {
		t.Error("Clear all is offered on an empty activity log")
	}
}

// data-confirm has to work on every form that carries it. It used to be read
// only inside the start/stop/delete handler, which returns early for every
// other action — so 13 of the 15 confirmations in the app never appeared,
// including "Run migrate? This changes the database".
func TestConfirmWorksOnAnyForm(t *testing.T) {
	out := renderNamed(t, "events", viewData{"Title": "Activity"})

	confirmAt := strings.Index(out, "f.dataset.confirm")
	if confirmAt < 0 {
		t.Fatal("no data-confirm handling in the layout at all")
	}
	// The generic handler must come before the app-action one, which is the
	// handler that used to own (and swallow) the attribute.
	actionAt := strings.Index(out, `/^\/apps\/\d+\/(start|stop|delete)$/`)
	if actionAt >= 0 && confirmAt > actionAt {
		t.Error("data-confirm is still handled inside the app-action handler, so other forms never prompt")
	}
	if !strings.Contains(out, "if (e.defaultPrevented) return;") {
		t.Error("the app-action handler does not check defaultPrevented, so a declined confirm still submits")
	}
	// A confirmation may sit on the button rather than the form when one form
	// has several submit buttons (the container-action list does exactly that).
	if !strings.Contains(out, "e.submitter.dataset") {
		t.Error("a data-confirm on the submitting button is ignored")
	}
}

// The create dialog polls about once a second and re-renders its step list each
// time. A bound :open re-asserts its own value on every tick, so a panel the
// user opened to watch a slow Laravel build closed itself a second later.
func TestCreateStepsStayOpenAcrossPolls(t *testing.T) {
	out := renderProject(t, nil)
	if strings.Contains(out, `:open="st.failed"`) {
		t.Error("create steps still bind :open directly to st.failed, which re-closes them on every poll")
	}
	for _, want := range []string{`:open="stepOpen(i, st)"`, `@toggle="openSteps[i] = $event.target.open"`} {
		if !strings.Contains(out, want) {
			t.Errorf("create steps do not track what the user opened: missing %q", want)
		}
	}
	// A failed step is still open by default — it is the one worth reading.
	if !strings.Contains(out, "!!st.failed") {
		t.Error("a failed step no longer opens itself")
	}
}

// The refresh and clear controls are icon-only. That is only acceptable if two
// things are true of every one of them: a data-tip label for anyone who cannot
// tell what the glyph means, and an aria-label — data-tip is a CSS ::after and
// reaches no screen reader at all, so without it the button is announced as
// nothing but "button".
func TestRefreshAndClearAreLabelledIconButtons(t *testing.T) {
	pages := map[string]string{
		"settings": renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, deployViewData()),
		"logs": renderNamed(t, "app_logs", viewData{
			"Title": "logs", "App": store.App{ID: 2, Name: "site", Slug: "site", Type: "static"},
			"Project": store.Project{Name: "Demo", Slug: "demo"}, "Logs": "x", "CanClear": true,
		}),
		"events": renderNamed(t, "events", viewData{
			"Title":  "Activity",
			"Events": []activityRow{{Activity: store.Activity{TS: "2026-08-15", Level: "info", Message: "did a thing"}}},
		}),
		"project": renderProjectWith(t, nil, viewData{
			"Activity": []store.Event{{TS: "2026-08-15", Level: "info", Message: "started web"}},
		}),
	}

	// Every icon-only control on the page, then the clear/refresh ones among
	// them — matched on what they say they do rather than on the markup around
	// them, which differs per page (the action sits on the form, not the button).
	icons := regexp.MustCompile(`<(?:button|a)[^>]*\biconbtn\b[^>]*>`)
	wanted := regexp.MustCompile(`(?i)data-tip="[^"]*(clear|refresh)`)
	for page, html := range pages {
		found := 0
		for _, tag := range icons.FindAllString(html, -1) {
			if !wanted.MatchString(tag) {
				continue // some other icon button (start, stop, settings…)
			}
			found++
			if !strings.Contains(tag, "data-tip=") {
				t.Errorf("%s: icon control has no hover label: %s", page, tag)
			}
			if !strings.Contains(tag, "aria-label=") {
				t.Errorf("%s: icon control has no accessible name — data-tip is decoration: %s", page, tag)
			}
		}
		if found == 0 {
			t.Errorf("%s: no icon-only refresh/clear control found at all", page)
		}
	}
}

// The Deploys card heads a sticky column that scrolls (overflow-y: auto), which
// clips a label drawn above it. Those two get the below-the-button variant, and
// the stylesheet has to define it.
func TestStickyCardTooltipsPointDown(t *testing.T) {
	out := renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, deployViewData())
	_ = out
	if !strings.Contains(appCSS(t), ".tip.tip-below::after") {
		t.Error("no tip-below rule in the stylesheet, so the variant does nothing")
	}
	i := strings.Index(out, `class="side-col is-sticky"`)
	if i < 0 {
		t.Fatal("no sticky side column")
	}
	if !strings.Contains(out[i:], "tip-below") {
		t.Error("the Deploys card's icon buttons label upwards, where the scrolling column clips them")
	}
}

// actionsViewData is a settings page with the Laravel maintenance commands.
func actionsViewData(result *actionResult) viewData {
	return viewData{
		"Actions": []apps.ContainerAction{
			{Key: "migrate-status", Label: "Migration status",
				Help: "List migrations and whether each has run. Changes nothing."},
			{Key: "migrate", Label: "Run migrations", Destroy: true,
				Help: "Apply pending migrations. Takes a database dump first."},
		},
		"ActionResult": result,
	}
}

// The maintenance commands have the Console tab to themselves, so they show
// expanded there — and running one lands on that tab, since the output is the
// only thing the button was pressed for.
func TestRunCommandLandsOnTheConsoleTab(t *testing.T) {
	out := renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, actionsViewData(nil))

	if !strings.Contains(out, `data-tab="console"`) {
		t.Fatal("no Console tab for an app that has commands")
	}
	if !strings.Contains(out, `settingsTabs('app'`) {
		t.Error("an ordinary visit does not open on the App tab")
	}

	ran := renderSettings(t, gitApp(), appSettingsForm{Name: "web"},
		actionsViewData(&actionResult{Label: "Migration status", Output: "Ran? Yes"}))
	if !strings.Contains(ran, `settingsTabs('console', false`) {
		t.Error("after running a command the page does not open on the Console tab")
	}
	if !strings.Contains(ran, "Ran? Yes") {
		t.Error("the command output is not on the page")
	}
}

// Each command reads as a labelled row — name, what it does underneath, and the
// run control in the same place on every row.
func TestActionRowsAreLabelledWithARunIcon(t *testing.T) {
	out := renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, actionsViewData(nil))

	rows := regexp.MustCompile(`(?s)<form class="action-row".*?</form>`).FindAllString(out, -1)
	if len(rows) != 2 {
		t.Fatalf("found %d command rows, want 2", len(rows))
	}
	for _, row := range rows {
		if !strings.Contains(row, `class="action-name"`) || !strings.Contains(row, `class="muted small action-help"`) {
			t.Errorf("a command row has no name/help pair:\n%s", row)
		}
		if !strings.Contains(row, "iconbtn") || !strings.Contains(row, `data-tip="Run"`) {
			t.Errorf("a command row has no run icon:\n%s", row)
		}
		if !strings.Contains(row, "aria-label=\"Run ") {
			t.Errorf("the run icon has no accessible name, so it announces as just \"button\":\n%s", row)
		}
	}
	// The destructive one is marked as such and still asks first.
	migrate := rows[1]
	if !strings.Contains(migrate, "changes data") {
		t.Error("the destructive command is not flagged in its row")
	}
	if !strings.Contains(migrate, "data-confirm=") {
		t.Error("the destructive command no longer asks for confirmation")
	}
}

// Running a command posts with fetch and opens the output under the row that
// was clicked — the page keeps its scroll position, its open panels and
// anything half-typed in the settings form below.
func TestActionsRunInPlace(t *testing.T) {
	out := renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, actionsViewData(nil))

	// Delegated plain JS, not a per-row component: this is the one control whose
	// whole job is to not reload the page, so it must not depend on a component
	// initialising.
	if !strings.Contains(out, `if (!form.classList || !form.classList.contains('action-row')) return;`) {
		t.Fatal("no delegated submit handler for the command rows")
	}
	if strings.Contains(out, "actionRow()") {
		t.Error("the rows still carry per-row Alpine state")
	}
	// Nothing anywhere in this path may navigate.
	if strings.Contains(out, "form.submit();") {
		t.Error("a fallback still submits the form, which reloads the page — the one thing this must not do")
	}
	// A declined confirmation must not run the command.
	if !strings.Contains(out, "if (e.defaultPrevented) return;") {
		t.Error("the handler ignores a declined confirmation and would go ahead anyway")
	}
	// The output element lives inside the row's own container.
	item := regexp.MustCompile(`(?s)<div class="action-item">.*?</div>\s*</div>`).FindString(out)
	if item == "" || !strings.Contains(item, `class="action-out"`) {
		t.Error("the output panel is not inside the row it belongs to")
	}
	// It still works without JS: a real action and method, not href="#".
	if !strings.Contains(out, `<form class="action-row" method="post" action="/apps/1/action"`) {
		t.Error("the form has no server-side fallback")
	}
}

// Disclosure markers are the same SVG chevron used everywhere else, not ▸/▾
// text. Those code points are missing from plenty of system fonts, where they
// render as tofu or at a size that does not match the row.
func TestDisclosureMarkersUseTheSVGChevron(t *testing.T) {
	settings := renderSettings(t, gitApp(), appSettingsForm{Name: "web"},
		mergeViewData(deployViewData(), actionsViewData(nil)))
	project := renderProject(t, nil)

	for name, out := range map[string]string{"settings": settings, "project": project} {
		if strings.Contains(out, `content: "▸"`) || strings.Contains(out, `content: "▾"`) {
			t.Errorf("%s: a disclosure marker is still a text triangle", name)
		}
	}
	// Every collapsible summary carries one.
	for _, want := range []string{
		`<summary class="deploy-head">` + "\n" + `      <span class="chevron">`,
		`<summary class="action-summary">` + "\n" + `      <span class="chevron">`,
	} {
		if !strings.Contains(settings, want) {
			t.Errorf("settings: a summary has no chevron: %q", want)
		}
	}
	// And the rule that turns it as the section opens.
	if !strings.Contains(appCSS(t), "details[open] > summary > .chevron") {
		t.Error("no rule rotates the chevron when a section opens")
	}
}

func mergeViewData(vds ...viewData) viewData {
	out := viewData{}
	for _, v := range vds {
		for k, val := range v {
			out[k] = val
		}
	}
	return out
}

// A non-JSON answer is not a network failure, and it is not a reason to
// navigate either. An older server, a CSRF rejection and an expired session all
// reply with a page; the row used to call every one of them "could not reach
// xdev", and then briefly to reload — which threw away the rest of the form.
func TestActionExplainsANonJSONAnswerInPlace(t *testing.T) {
	out := renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, actionsViewData(nil))

	if !strings.Contains(out, "your session or CSRF token expired") {
		t.Error("a 401/403 is not explained as the expired session it is")
	}
	if !strings.Contains(out, "answered with a page rather than JSON") {
		t.Error("an unexpected page answer is not reported as such")
	}
	// The "no answer" wording is reserved for a fetch that actually threw.
	i := strings.Index(out, "no answer from xdev")
	j := strings.Index(out, ".catch(function () {")
	if i < 0 || j < 0 || i < j {
		t.Error("the unreachable message is not confined to the catch block")
	}
	if strings.Contains(out, "could not reach xdev — check that it is still running") {
		t.Error("the old blanket message is still there")
	}
}

// This form carries <input name="action">, and a named control shadows the
// form's own property: form.action is that input element, which stringifies
// into a URL as "[object HTMLInputElement]". Every request went to
// /apps/<id>/[object HTMLInputElement] and came back 404. The attribute has to
// be read explicitly — the same reason layout.html has always done so.
func TestActionURLIsReadFromTheAttribute(t *testing.T) {
	out := renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, actionsViewData(nil))

	// The shadowing input is what makes this necessary; if it is ever renamed,
	// this test should be revisited rather than silently kept.
	if !strings.Contains(out, `<input type="hidden" name="action" value="migrate-status">`) {
		t.Fatal("the action field is no longer named \"action\" — re-check whether the shadowing still applies")
	}
	if !strings.Contains(out, `var url = form.getAttribute('action');`) {
		t.Error("the request URL is not read from the attribute")
	}
	// Nothing may read the property instead.
	for _, bad := range []string{"fetch(form.action", "e.target.action", "form.action,"} {
		if strings.Contains(out, bad) {
			t.Errorf("%q reads the shadowed property and would post to [object HTMLInputElement]", bad)
		}
	}
}

// The status dot is styled for a block: top-aligned with a margin above, so it
// lines up with the first line of a two-line entry. A single-line row has to
// undo both, and undoing only the margin leaves the dot floating above the word
// it labels. One rule covers every such row, including the command output's.
func TestStatusDotIsCentredOnSingleLineRows(t *testing.T) {
	out := renderSettings(t, gitApp(), appSettingsForm{Name: "web"}, actionsViewData(nil))

	_ = out
	rule := regexp.MustCompile(`(?s)([-.\w\s,]*?\.action-out-head \.status)\s*\{([^}]*)\}`).FindStringSubmatch(appCSS(t))
	if rule == nil {
		t.Fatal("nothing resets the status dot inside a command's output header")
	}
	if !strings.Contains(rule[2], "align-self: center") {
		t.Errorf("the reset does not re-centre the dot: %q", rule[2])
	}
	if !strings.Contains(rule[2], "margin: 0") {
		t.Errorf("the reset does not drop the block margin: %q", rule[2])
	}
	// And it is shared rather than copied per row — the copies are how one gets
	// missed.
	for _, also := range []string{".deploy-head .status", ".app-card-head .status", ".status-label .status"} {
		if !strings.Contains(rule[1], also) {
			t.Errorf("%s is not covered by the shared reset", also)
		}
	}
}

func TestActivityKindAndDayLabel(t *testing.T) {
	for msg, want := range map[string]string{
		"Started app API": "start", "Restarted shared MariaDB": "start", "Stopped app UI": "stop",
		"Deployed abc123 to web": "deploy", "Deleted app old": "delete", "Cleared 12 activity entries": "delete",
		"Added shared WordPress plugins akismet": "create", "Renamed project": "info",
	} {
		if got := activityKind("info", msg); got != want {
			t.Errorf("activityKind(%q) = %q, want %q", msg, got, want)
		}
	}
	if activityKind("error", "Started app API") != "error" {
		t.Error("an error entry should read as an error whatever its verb")
	}
	now := time.Date(2026, 10, 24, 15, 0, 0, 0, time.Local)
	for in, want := range map[time.Time]string{
		now.Add(-2 * time.Hour):                       "Today",
		now.AddDate(0, 0, -1):                         "Yesterday",
		now.AddDate(0, 0, -3):                         "Wednesday 21 October",
		time.Date(2025, 3, 1, 9, 0, 0, 0, time.Local): "1 March 2025",
	} {
		if got := dayLabel(in, now); got != want {
			t.Errorf("dayLabel(%v) = %q, want %q", in, got, want)
		}
	}
}

// Export is the whole filtered log, not the page: CSV by default, JSON on ask.
func TestActivityExport(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "xdev.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	srv := &Server{store: st}
	for i := 0; i < 30; i++ {
		st.AddEvent(0, 0, "info", fmt.Sprintf("entry, %d", i))
	}
	rec := httptest.NewRecorder()
	srv.handleEventsExport(rec, httptest.NewRequest("GET", "/events/export", nil))
	body := rec.Body.String()
	if !strings.HasPrefix(body, "time,level,project,app,message\n") || strings.Count(body, "\n") != 31 ||
		!strings.Contains(body, `"entry, 29"`) {
		t.Errorf("csv export:\n%s", body)
	}
	rec = httptest.NewRecorder()
	srv.handleEventsExport(rec, httptest.NewRequest("GET", "/events/export?format=json", nil))
	var rows []map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || len(rows) != 30 || rows[0]["message"] != "entry, 29" {
		t.Errorf("json export: %d rows, %v", len(rows), err)
	}
}
