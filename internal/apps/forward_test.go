package apps

import (
	"testing"

	"xdev/internal/store"
)

// TestForwardPaths: a files-only site sends /api/* and /adm* to an app with a
// port; the store lists one route per hostname; bad input is refused and
// clearing the paths turns it off.
func TestForwardPaths(t *testing.T) {
	svc, st, proj := editFixture(t)
	cms, err := st.CreateApp(store.App{ProjectID: proj.ID, Name: "cms", Slug: "cms", Type: store.TypeStatic,
		ServeMode: store.ServeCommand, Port: 20031, Domain: "cms.demo.test"})
	if err != nil {
		t.Fatal(err)
	}
	site, err := st.CreateApp(store.App{ProjectID: proj.ID, Name: "site", Slug: "site", Type: store.TypeStatic,
		ServeMode: store.ServeStatic, Domain: "site.demo.test"})
	if err != nil {
		t.Fatal(err)
	}
	st.ReplaceAppDomains(site.ID, []string{"site.demo.test", "www.site.demo.test"}, nil, true, "internal")
	edit := func(paths string, to int64) (store.App, error) {
		return svc.Update(site.ID, EditOpts{Name: "site", Domain: "site.demo.test, www.site.demo.test", ServeMode: store.ServeStatic, ForwardPaths: paths, ForwardTo: to})
	}

	for _, bad := range []struct {
		paths string
		to    int64
	}{
		{"/api/*", 0},             // no app
		{"", cms.ID},              // no paths
		{"api/*", cms.ID},         // not from the root
		{"/a*b", cms.ID},          // * in the middle
		{"/*", cms.ID},            // the whole site
		{"/_xdev/deploy", cms.ID}, // xdev's own
		{"/api/*", site.ID},       // itself
		{"/api/*", 9999},          // no such app
	} {
		if _, err := edit(bad.paths, bad.to); err == nil {
			t.Errorf("%q → %d should have been refused", bad.paths, bad.to)
		}
	}
	noPort, _ := st.CreateApp(store.App{ProjectID: proj.ID, Name: "files", Slug: "files", Type: store.TypeStatic, ServeMode: store.ServeStatic})
	if _, err := edit("/api/*", noPort.ID); err == nil {
		t.Error("an app without a port can't take paths")
	}

	got, err := edit(" /api/*,/adm*  /preview/*", cms.ID)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got.ForwardPaths != "/api/*, /adm*, /preview/*" || got.ForwardTo != cms.ID {
		t.Errorf("saved %q → %d", got.ForwardPaths, got.ForwardTo)
	}
	routes, err := st.ForwardRoutes()
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[0].Host != "site.demo.test" || routes[1].Host != "www.site.demo.test" ||
		routes[0].Port != 20031 || len(routes[0].Paths) != 3 || routes[0].Paths[1] != "/adm*" {
		t.Errorf("routes = %+v", routes)
	}

	if _, err := edit("", 0); err != nil {
		t.Fatalf("turning it off: %v", err)
	}
	if routes, _ := st.ForwardRoutes(); len(routes) != 0 {
		t.Errorf("still routed: %+v", routes)
	}
}

// TestCreateWithForwardPaths: the add-app form takes the same paths, checked
// before anything is made, and the new app is routed with them at once.
func TestCreateWithForwardPaths(t *testing.T) {
	svc, st, proj := editFixture(t)
	cms, err := st.CreateApp(store.App{ProjectID: proj.ID, Name: "cms", Slug: "cms", Type: store.TypeStatic,
		ServeMode: store.ServeCommand, Port: 20031, Domain: "cms.demo.test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(proj.ID, CreateOpts{Name: "bad", Type: store.TypeStatic, Domain: "bad.demo.test", ForwardPaths: "/*", ForwardTo: cms.ID}); err == nil {
		t.Error("the whole site as a path should have been refused")
	}
	if apps, _ := st.ListAppsByProject(proj.ID); len(apps) != 1 {
		t.Errorf("a refused create left %d apps", len(apps))
	}

	site, err := svc.Create(proj.ID, CreateOpts{Name: "site", Type: store.TypeStatic, Domain: "site.demo.test", ForwardPaths: "/api/*,/adm*", ForwardTo: cms.ID})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if site.ForwardPaths != "/api/*, /adm*" || site.ForwardTo != cms.ID {
		t.Errorf("saved %q → %d", site.ForwardPaths, site.ForwardTo)
	}
	routes, _ := st.ForwardRoutes()
	if len(routes) != 1 || routes[0].Host != "site.demo.test" || routes[0].Port != 20031 {
		t.Errorf("routes = %+v", routes)
	}
}
