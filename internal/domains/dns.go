package domains

import (
	"encoding/binary"
	"errors"
	"log"
	"net"
	"strings"
	"sync"
)

// DNS answers queries for xdev's local hostnames with loopback (A 127.0.0.1,
// AAAA ::1), so local domains resolve without a hosts-file entry per app. macOS
// sends a domain's queries here once /etc/resolver/<domain> names this server
// (see resolver.go) — one file per project domain covers every app added to it
// later, where the hosts file needed an edit, and a password, for each.
//
// It knows only the names it is given: any other name is NXDOMAIN. Answers carry
// a 5s TTL so a new or removed app takes effect at once.
type DNS struct {
	mu    sync.RWMutex
	names map[string]bool
}

// SetNames replaces the hostnames DNS answers for.
func (d *DNS) SetNames(hosts []string) {
	m := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		m[strings.ToLower(strings.TrimSuffix(h, "."))] = true
	}
	d.mu.Lock()
	d.names = m
	d.mu.Unlock()
}

func (d *DNS) has(name string) bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.names[name]
}

// Serve answers queries on pc until it is closed.
func (d *DNS) Serve(pc net.PacketConn) {
	buf := make([]byte, 1500)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				log.Printf("local dns: %v", err)
			}
			return
		}
		if resp := d.answer(buf[:n]); resp != nil {
			pc.WriteTo(resp, addr)
		}
	}
}

const (
	typeA    = 1
	typeAAAA = 28
	classIN  = 1
	ttl      = 5
)

// answer builds the response to one query message, or nil for anything that is
// not a well-formed standard query (dropped, as a resolver expects).
func (d *DNS) answer(q []byte) []byte {
	if len(q) < 12 || q[2]&0x80 != 0 || q[2]&0x78 != 0 || binary.BigEndian.Uint16(q[4:]) != 1 {
		return nil // too short, a response, not opcode QUERY, or not exactly one question
	}
	name, end, ok := readName(q, 12)
	if !ok || end+4 > len(q) {
		return nil
	}
	qtype := binary.BigEndian.Uint16(q[end:])
	qclass := binary.BigEndian.Uint16(q[end+2:])
	question := q[12 : end+4]

	resp := make([]byte, 12, 12+len(question)+28)
	copy(resp, q[:2])                 // id
	resp[2] = 0x80 | 0x04 | q[2]&0x01 // QR, AA, echo RD
	resp[3] = 0x80                    // RA
	binary.BigEndian.PutUint16(resp[4:], 1)
	resp = append(resp, question...)

	if !d.has(name) {
		resp[3] |= 3 // NXDOMAIN
		return resp
	}
	var rdata []byte
	switch {
	case qclass != classIN:
	case qtype == typeA:
		rdata = net.IPv4(127, 0, 0, 1).To4()
	case qtype == typeAAAA:
		rdata = net.IPv6loopback
	}
	if rdata == nil {
		return resp // the name exists, just not with this record type: NOERROR, no answer
	}
	binary.BigEndian.PutUint16(resp[6:], 1)
	rr := []byte{0xC0, 12, 0, 0, 0, classIN, 0, 0, 0, ttl, 0, byte(len(rdata))} // name → the question's
	binary.BigEndian.PutUint16(rr[2:], qtype)
	resp = append(resp, rr...)
	return append(resp, rdata...)
}

// readName decodes the uncompressed name at off (queries never compress their
// one question), lowercased and without the trailing dot.
func readName(msg []byte, off int) (string, int, bool) {
	var labels []string
	for total := 0; off < len(msg); {
		n := int(msg[off])
		off++
		if n == 0 {
			return strings.ToLower(strings.Join(labels, ".")), off, len(labels) > 0
		}
		if n > 63 || off+n > len(msg) {
			return "", 0, false
		}
		if total += n + 1; total > 255 {
			return "", 0, false
		}
		labels = append(labels, string(msg[off:off+n]))
		off += n
	}
	return "", 0, false
}
