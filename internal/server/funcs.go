package server

import (
	"encoding/json"
	"fmt"
	"html/template"
	"strconv"
	"strings"
	"time"

	"xdev/internal/apps"
	"xdev/internal/store"
)

// healthOf answers the status funcs below; New points it at the app service.
// Nil (a template test) means "nothing observed", so a stored status shows as is.
var healthOf func(id int64) apps.Health

// busyOf says what is being done to an app right now ("starting"/"stopping");
// New points it at the app service.
var busyOf func(id int64) string

// observed is what an app's status dot shows: its stored status, unless the app
// should be running and the status watcher saw something short of up.
func observed(a store.App) (state, detail string) {
	if busyOf != nil {
		if doing := busyOf(a.ID); doing != "" {
			return doing, ""
		}
	}
	if a.Status != store.AppRunning || healthOf == nil {
		return a.Status, ""
	}
	switch h := healthOf(a.ID); h.State {
	case apps.HealthStarting, apps.HealthUnreachable, apps.HealthDegraded:
		return h.State, h.Detail
	}
	return a.Status, ""
}

// localTime shows a stored UTC timestamp ("2006-01-02 15:04:05" or RFC 3339)
// in this server's time zone, the way the Activity page does. Anything else is
// returned untouched.
func localTime(ts string) string {
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339} {
		if t, err := time.ParseInLocation(layout, ts, time.UTC); err == nil {
			return t.Local().Format("2006-01-02 15:04:05")
		}
	}
	return ts
}

// tmplFuncs are small formatting helpers available to all templates.
func tmplFuncs() template.FuncMap {
	return template.FuncMap{
		// statusClass / statusTitle render an app's status dot and its tooltip
		// from what is observed, not only what was last asked for (see observed).
		"statusClass": func(a store.App) string { st, _ := observed(a); return st },
		"statusTitle": func(a store.App) string {
			st, detail := observed(a)
			if detail != "" {
				return st + " — " + detail
			}
			return st
		},
		"localTime": localTime,
		// portSuffix is ":<port>" for a non-default HTTPS port, "" for 443.
		"portSuffix": func(port int) string {
			if port == 0 || port == 443 {
				return ""
			}
			return ":" + strconv.Itoa(port)
		},
		// asset is a static file's versioned URL (assets.go).
		"asset": asset,
		// mib converts a byte count to whole mebibytes.
		"mib": func(b int64) int64 { return b / 1024 / 1024 },
		// cores turns a per-container CPU percent (100 = one core) into cores.
		"cores": func(pct float64) string { return strconv.FormatFloat(pct/100, 'f', 2, 64) },
		// f2 formats a float with two decimal places.
		"f2": func(f float64) string { return strconv.FormatFloat(f, 'f', 2, 64) },
		// f1 formats a float with one decimal place.
		"f1": func(f float64) string { return strconv.FormatFloat(f, 'f', 1, 64) },
		// gib formats a byte count as gibibytes with one decimal.
		"gib": func(b uint64) string { return fmt.Sprintf("%.1f", float64(b)/1073741824) },
		// dbuse looks a container's latest sample out of the usage map. Unlike
		// the builtin `index`, which errors on a nil map, indexing a nil Go map
		// yields the zero value — so a page rendered without usage data (a test
		// fixture, a collector that has not ticked yet) shows "—" rather than
		// failing to render at all.
		"dbuse": func(m map[string]store.DBMetric, key string) store.DBMetric { return m[key] },
		// hasPrefix drives active-nav-link highlighting from the request path.
		"hasPrefix": strings.HasPrefix,
		// trimPrefix shortens a URL for display (the link still carries the
		// scheme; "http://" in the visible text is noise beside a host:port).
		"trimPrefix": strings.TrimPrefix,
		// dict builds a map from alternating key/value pairs, for passing named
		// args to a shared sub-template ({{template "x" dict "K" v ...}}).
		"dict": func(kv ...any) (map[string]any, error) {
			if len(kv)%2 != 0 {
				return nil, fmt.Errorf("dict: odd argument count")
			}
			m := make(map[string]any, len(kv)/2)
			for i := 0; i < len(kv); i += 2 {
				k, ok := kv[i].(string)
				if !ok {
					return nil, fmt.Errorf("dict: key %d not a string", i)
				}
				m[k] = kv[i+1]
			}
			return m, nil
		},
		// json renders a value as JSON for a JavaScript context — Alpine's x-data
		// on the settings page seeds its rows from Go this way. HTML-escaping of
		// the attribute is transparent to the browser's JS parser.
		"json": func(v any) (string, error) {
			b, err := json.Marshal(v)
			if err != nil {
				return "", err
			}
			return string(b), nil
		},
		// initials renders a two-letter avatar badge from an email address.
		"initials": func(email string) string {
			local, _, _ := strings.Cut(email, "@")
			local = strings.ToUpper(local)
			if len(local) >= 2 {
				return local[:2]
			}
			return local
		},
	}
}
