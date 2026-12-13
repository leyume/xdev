package server

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"xdev/internal/proxy"
)

// caTrust caches whether the local CA root is trusted: the check verifies a
// certificate against the system store, which is too slow for every page view
// and changes about once per install.
var caTrust struct {
	sync.Mutex
	at   time.Time
	hint string
}

// trustHint returns the command that makes local HTTPS trusted, or "" when it
// already is — or when there is no local root to trust yet. The root lives in
// xdev's data dir when Caddy (or ngx, which signs with Caddy's root) runs as a
// container, else in Caddy's own data dir.
func (s *Server) trustHint() string {
	caTrust.Lock()
	defer caTrust.Unlock()
	if time.Since(caTrust.at) < 5*time.Minute {
		return caTrust.hint
	}
	caTrust.at, caTrust.hint = time.Now(), ""
	root := filepath.Join(s.cfg.DataDir, "caddy", "pki", "authorities", "local", "root.crt")
	if _, err := os.Stat(root); err != nil {
		var ok bool
		if root, ok = proxy.LocalCARoot("local"); !ok {
			return ""
		}
	}
	if !proxy.LocalCATrusted(root) {
		caTrust.hint = proxy.TrustCommand(root)
	}
	return caTrust.hint
}
