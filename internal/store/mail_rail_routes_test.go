package store

import "testing"

// TestMailRailRoutes: a mail app with Rail on a hostname of its own gets
// /rail/* on its admin console host sent to Rail's port; a mail app without
// Rail's row, and a compose app with two service domains, get nothing.
func TestMailRailRoutes(t *testing.T) {
	st := testStore(t)
	p, err := st.CreateProject(Project{Name: "Biz", Slug: "biz", BaseDomain: "biz.com", Environment: "prod",
		NetworkName: "xdev_biz", Dir: "/tmp/biz"})
	if err != nil {
		t.Fatal(err)
	}
	app := func(name, typ string, svc []ServiceDomain) {
		t.Helper()
		a, err := st.CreateApp(App{ProjectID: p.ID, Name: name, Slug: name, Type: typ, Port: 20100})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.ReplaceAppDomains(a.ID, []string{name + ".biz.com"}, svc, false, "letsencrypt"); err != nil {
			t.Fatal(err)
		}
	}
	app("mail", TypeMail, []ServiceDomain{{Host: "admin.biz.com", Port: 20019}, {Host: "rail.biz.com", Port: 20020}})
	app("mail2", TypeMail, []ServiceDomain{{Host: "admin2.biz.com", Port: 20029}})
	app("stack", TypeCompose, []ServiceDomain{{Host: "a.biz.com", Port: 20039}, {Host: "b.biz.com", Port: 20040}})

	routes, err := st.MailRailRoutes()
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 || routes[0].Host != "admin.biz.com" || routes[0].Port != 20020 ||
		len(routes[0].Paths) != 1 || routes[0].Paths[0] != "/rail/*" {
		t.Errorf("routes = %+v", routes)
	}
}
