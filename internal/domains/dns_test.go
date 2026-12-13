package domains

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestDNSAnswersThroughGoResolver puts the server behind Go's own resolver, so
// the wire format is checked by a real client: known names get loopback, an
// unknown one is NXDOMAIN.
func TestDNSAnswersThroughGoResolver(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	d := &DNS{}
	d.SetNames([]string{"shop.test", "API.Shop.test."})
	go d.Serve(pc)

	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", pc.LocalAddr().String())
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, host := range []string{"shop.test", "api.shop.test"} {
		ips, err := r.LookupIP(ctx, "ip", host)
		if err != nil {
			t.Fatalf("lookup %s: %v", host, err)
		}
		var v4, v6 bool
		for _, ip := range ips {
			v4 = v4 || ip.Equal(net.IPv4(127, 0, 0, 1))
			v6 = v6 || ip.Equal(net.IPv6loopback)
		}
		if !v4 || !v6 {
			t.Errorf("%s resolved to %v, want 127.0.0.1 and ::1", host, ips)
		}
	}
	_, err = r.LookupIP(ctx, "ip4", "nope.shop.test")
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
		t.Errorf("unknown name: err = %v, want not found", err)
	}
}

// TestDNSIgnoresGarbage: a malformed packet gets no reply rather than a crash.
func TestDNSIgnoresGarbage(t *testing.T) {
	d := &DNS{}
	for _, q := range [][]byte{nil, {1, 2, 3}, make([]byte, 12), append(make([]byte, 12), 0xff, 0xff)} {
		if d.answer(q) != nil {
			t.Errorf("answer(%v) should be nil", q)
		}
	}
}

func TestZoneAndValidZone(t *testing.T) {
	bases := []string{"demo.local", "shop.test", "local"}
	for host, want := range map[string]string{
		"api.demo.local": "demo.local",
		"demo.local":     "demo.local",
		"a.b.shop.test": "shop.test",
		"other.dev":     "other.dev", // no project domain covers it: just itself
		"notdemo.local":  "notdemo.local",
	} {
		if got := Zone(host, bases); got != want {
			t.Errorf("Zone(%q) = %q, want %q", host, got, want)
		}
	}
	for _, bad := range []string{"../etc/x", "a/b.test", "test", "", "-x.test", "a..test"} {
		if ValidZone(bad) {
			t.Errorf("ValidZone(%q) should be false", bad)
		}
	}
}

// TestWriteResolvers: it writes the zones asked for, removes its own files for
// zones no longer wanted, and never touches another tool's file.
func TestWriteResolvers(t *testing.T) {
	dir := t.TempDir()
	foreign := filepath.Join(dir, "kiri.local")
	os.WriteFile(foreign, []byte("nameserver 127.0.0.1\nport 53535\n"), 0o644)

	if err := WriteResolvers(dir, 53553, []string{"demo.local", "shop.test"}); err != nil {
		t.Fatal(err)
	}
	if !Covered(dir, 53553, "api.demo.local") || !Covered(dir, 53553, "shop.test") {
		t.Error("zones written but hosts under them are not covered")
	}
	if Covered(dir, 1234, "shop.test") {
		t.Error("a file for another port must not count as covering")
	}
	if err := WriteResolvers(dir, 53553, []string{"shop.test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "demo.local")); !os.IsNotExist(err) {
		t.Error("the dropped zone's file is still there")
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Error("another tool's resolver file was removed")
	}
	if err := WriteResolvers(dir, 53553, []string{"../evil"}); err == nil {
		t.Error("a path-like zone must be refused")
	}
}
