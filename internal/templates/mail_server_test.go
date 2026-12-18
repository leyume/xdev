package templates

import (
	"strings"
	"testing"

	"xdev/internal/store"
)

// TestMailServerChoice: a mail app runs RML unless Stalwart's official image
// was chosen; either way its config lives in a named volume, so `down` can't
// leave the server booting into first-time setup.
func TestMailServerChoice(t *testing.T) {
	d := Data{ProjectSlug: "demo", NetworkName: "xdev_demo", AppSlug: "mail",
		AppType: "mail", Env: "prod", HostPort: 20000, AdminerPort: 20001}
	for _, tc := range []struct{ choice, image string }{
		{"", MailImageRML},
		{store.MailRML, MailImageRML},
		{"nonsense", MailImageRML},
		{store.MailStalwart, MailImageStalwart},
	} {
		d.AppImage = MailImage(store.MailServerOr(tc.choice))
		out, err := RenderCompose("mail", d)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"image: " + tc.image, "- mail_config:/etc/stalwart", "\n  mail_config:\n"} {
			if !strings.Contains(out, want) {
				t.Errorf("%q: compose missing %q", tc.choice, want)
			}
		}
	}
	d.AppImage = "" // a caller that didn't choose still gets RML, never a blank image
	if out, _ := RenderCompose("mail", d); !strings.Contains(out, "image: "+MailImageRML) {
		t.Error("an unchosen mail server must render RML")
	}
}

// TestRailKeepsServerSettings: the Rail block the Services tab inserts carries
// the mail server's API address and the metrics/admin logins from _/.env, so
// switching Rail off and on doesn't lose the admin console's Dashboard data.
func TestRailKeepsServerSettings(t *testing.T) {
	out, err := RenderPartial("mail", "rail_service", Data{ProjectSlug: "demo", AppSlug: "mail", Env: "prod", RailPort: 20002})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"STALWART_URL: http://mail:8080",
		"STALWART_METRICS_USER: ${RAIL_METRICS_USER:-}",
		"STALWART_METRICS_PASSWORD: ${RAIL_METRICS_PASSWORD:-}",
		"STALWART_ADMIN_USER: ${RAIL_STALWART_ADMIN_USER:-}",
		"STALWART_ADMIN_PASSWORD: ${RAIL_STALWART_ADMIN_PASSWORD:-}",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rail block missing %q", want)
		}
	}
}
