package domains

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ResolverDir is where macOS looks for per-domain resolver files (resolver(5)).
const ResolverDir = "/etc/resolver"

const resolverMarker = "# managed by xdev — local domains answered by xdev's DNS"

// resolverFile is the content xdev writes for each domain it resolves.
func resolverFile(port int) string {
	return resolverMarker + "\nnameserver 127.0.0.1\nport " + strconv.Itoa(port) + "\n"
}

// domainRe is a hostname: dot-separated labels of letters, digits and inner
// hyphens. write-resolver runs as root and names a file after each domain, so
// nothing else ("../", "/") may get through.
var domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// ValidZone reports whether d can name a resolver file.
func ValidZone(d string) bool { return len(d) <= 253 && domainRe.MatchString(d) }

// Zone is the resolver domain that covers host: the longest of bases (the
// projects' base domains) that host is or ends in, else host itself. One file
// per project domain means apps added to it later resolve with no new prompt.
func Zone(host string, bases []string) string {
	best := ""
	for _, b := range bases {
		if (host == b || strings.HasSuffix(host, "."+b)) && len(b) > len(best) && strings.Contains(b, ".") {
			best = b
		}
	}
	if best == "" {
		return host
	}
	return best
}

// Covered reports whether a resolver file in dir sends host's queries to the
// xdev DNS on port.
func Covered(dir string, port int, host string) bool {
	want := resolverFile(port)
	for d := host; strings.Contains(d, "."); d = d[strings.Index(d, ".")+1:] {
		if b, err := os.ReadFile(filepath.Join(dir, d)); err == nil && string(b) == want {
			return true
		}
	}
	return false
}

// WriteResolvers makes dir hold exactly one xdev resolver file per zone: it
// writes the missing ones and removes xdev's files for zones no longer listed.
// Files it did not write (another tool's, like Kiri's) are never touched.
func WriteResolvers(dir string, port int, zones []string) error {
	want := map[string]bool{}
	for _, z := range zones {
		if !ValidZone(z) {
			return fmt.Errorf("not a domain: %q", z)
		}
		want[z] = true
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if b, err := os.ReadFile(p); err == nil && strings.HasPrefix(string(b), resolverMarker) && !want[e.Name()] {
			os.Remove(p)
		}
	}
	for z := range want {
		if err := os.WriteFile(filepath.Join(dir, z), []byte(resolverFile(port)), 0o644); err != nil {
			return err
		}
	}
	return nil
}
