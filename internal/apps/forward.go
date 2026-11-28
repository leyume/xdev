package apps

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"xdev/internal/store"
)

// forwardPathRE is a path both proxies can route: from the root, the characters
// ngx takes in a SITES path entry, and at most a trailing * for "and under it".
var forwardPathRE = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*\*?$`)

// validForward checks the paths an app sends to another app and returns them
// tidied ("/api/*, /adm*"). Both blank turns it off. The other app has to listen
// on a port, since that is where the paths go; a path for the whole site, or
// xdev's own /_xdev/, is refused.
func (s *Service) validForward(app store.App, raw string, to int64) (string, int64, error) {
	paths := store.SplitPaths(raw)
	switch {
	case len(paths) == 0 && to == 0:
		return "", 0, nil
	case len(paths) == 0:
		return "", 0, errors.New("say which paths go to the other app, e.g. /api/*, /adm*")
	case to == 0:
		return "", 0, errors.New("choose the app those paths go to")
	case to == app.ID:
		return "", 0, errors.New("paths can't be sent to the app itself")
	}
	for _, p := range paths {
		switch {
		case !forwardPathRE.MatchString(p):
			return "", 0, fmt.Errorf("%q isn't a path xdev can route: start it with /, letters, digits and . _ ~ - / only, with * only at the end", p)
		case p == "/" || p == "/*":
			return "", 0, errors.New("that's the whole site: point the domain at the other app instead")
		case strings.HasPrefix(p, "/_xdev"):
			return "", 0, errors.New("/_xdev/ is xdev's own (deploy endpoints)")
		}
	}
	target, err := s.store.AppByID(to)
	if err != nil {
		return "", 0, fmt.Errorf("no app %d to send paths to", to)
	}
	if target.Port == 0 {
		return "", 0, fmt.Errorf("%s doesn't listen on a port, so it can't take paths", target.Name)
	}
	return strings.Join(paths, ", "), to, nil
}
