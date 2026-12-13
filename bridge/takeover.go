package main

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The same app may take over its own stream. AirAudio opens the new
// connection about a second before it closes the old one when it changes its
// source address or reconnects, and the one-reader rule then answered 409. A
// GET /v1/pcm that finds a reader attached replaces it when both connections
// belong to the same Android app (uid), found in the kernel's socket tables
// only then, for both connections at once. A different app, an app that
// cannot be told (no table, as off Linux, no entry, or more than one), keeps
// getting 409, so two different clients that both reconnect by themselves
// cannot push each other off in a loop; and one takeover a second at most,
// so that one app cannot either.

// procNet holds the kernel's tcp and tcp6 socket tables; tests point it at
// a fake one.
var procNet = "/proc/net"

// uidLookupLimit bounds one look at the tables: they are small on a phone
// (a few hundred lines), and the look comes only when a second stream is
// asked for while one is attached. A look that takes longer is left behind
// and the streams count as not told.
const uidLookupLimit = 100 * time.Millisecond

// takeoverGap is the least time between two takeovers.
var takeoverGap = time.Second

// lookUIDs is connUIDs; tests hold two takeovers in it at once.
var lookUIDs = connUIDs

// conn is one connection to the stream as the server sees it: the client's
// address and port, and the server's own.
type conn struct{ client, server string }

// connUIDs is the uid that owns the client's end of each connection, -1 for
// one that cannot be told within uidLookupLimit.
func connUIDs(conns ...conn) []int {
	uids := make([]int, len(conns))
	for i := range uids {
		uids[i] = -1
	}
	ends := make([]sockEnds, len(conns))
	for i, c := range conns {
		var ok bool
		if ends[i], ok = parseEnds(c); !ok {
			return uids
		}
	}
	found := make(chan []int, 1)
	dir := procNet
	go func() { found <- uidsInTables(dir, ends) }()
	timer := time.NewTimer(uidLookupLimit)
	defer timer.Stop()
	select {
	case u := <-found:
		return u
	case <-timer.C:
		return uids
	}
}

// sockEnds is a connection's two ends, parsed.
type sockEnds struct {
	clientIP, serverIP     net.IP
	clientPort, serverPort int
}

func parseEnds(c conn) (sockEnds, bool) {
	var e sockEnds
	var ok1, ok2 bool
	e.clientIP, e.clientPort, ok1 = parseHostPort(c.client)
	e.serverIP, e.serverPort, ok2 = parseHostPort(c.server)
	return e, ok1 && ok2
}

func parseHostPort(addr string) (net.IP, int, bool) {
	host, port, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	p, perr := strconv.Atoi(port)
	return ip, p, err == nil && ip != nil && perr == nil
}

// uidsInTables reads tcp and tcp6 once each and returns each connection's
// uid: -1 when no line, or more than one, is its client end.
func uidsInTables(dir string, ends []sockEnds) []int {
	uids := make([]int, len(ends))
	matches := make([]int, len(ends))
	for _, name := range []string{"tcp", "tcp6"} {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(f, 4<<20))
		f.Close()
		scanTable(data, ends, uids, matches)
	}
	for i := range uids {
		if matches[i] != 1 {
			uids[i] = -1
		}
	}
	return uids
}

// scanTable looks in /proc/net/tcp or tcp6 for each connection's client
// end: a line in state 01 (established) whose local address is the client's
// and whose remote address is the server's own, the address and port it
// accepted the connection on. A line in another state (TIME_WAIT, uid 0, say)
// or with another remote end is someone else's. It counts the matches and
// keeps the uid of the last. Addresses are hex: IPv4 as one 32-bit word,
// IPv6 as four, each word in the kernel's (little-endian) byte order; an
// IPv4 end on a dual-stack socket appears as ::ffff:a.b.c.d.
func scanTable(data []byte, ends []sockEnds, uids, matches []int) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 8 || f[3] != "01" { // the header's state is "st"
			continue
		}
		lip, lport, ok1 := tableAddr(f[1])
		rip, rport, ok2 := tableAddr(f[2])
		uid, err := strconv.Atoi(f[7])
		if !ok1 || !ok2 || err != nil || uid < 0 {
			continue
		}
		for i, e := range ends {
			if lport == e.clientPort && rport == e.serverPort && lip.Equal(e.clientIP) && rip.Equal(e.serverIP) {
				uids[i] = uid
				matches[i]++
			}
		}
	}
}

// tableAddr parses one ADDR:PORT field of the tables.
func tableAddr(s string) (net.IP, int, bool) {
	addr, hexPort, ok := strings.Cut(s, ":")
	if !ok {
		return nil, 0, false
	}
	p, err := strconv.ParseUint(hexPort, 16, 16)
	if err != nil {
		return nil, 0, false
	}
	raw, err := hex.DecodeString(addr)
	if err != nil || (len(raw) != 4 && len(raw) != 16) {
		return nil, 0, false
	}
	for w := 0; w < len(raw); w += 4 { // each word's bytes back to network order
		raw[w], raw[w+1], raw[w+2], raw[w+3] = raw[w+3], raw[w+2], raw[w+1], raw[w]
	}
	return net.IP(raw), int(p), true
}

// reader is the stream that holds the reader slot.
type reader struct {
	conn                 // its connection
	stop   chan struct{} // closed to make it give way
	once   sync.Once
	handed chan struct{} // closed when the slot is handed to it (a takeover)
}

func newReader(c conn) *reader {
	return &reader{conn: c, stop: make(chan struct{}), handed: make(chan struct{})}
}

func (rd *reader) giveWay() { rd.once.Do(func() { close(rd.stop) }) }

// attachAs attaches the stream of connection c and records it as the slot's
// owner, in one step; nil when another stream holds the slot, or a takeover
// has it reserved.
func (r *ring) attachAs(c conn) *reader {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.attachLocked() {
		return nil
	}
	r.owner = newReader(c)
	return r.owner
}

// release ends rd's hold on the slot. When a takeover waits for it, the slot
// goes to the taker in the same step, under the ring's lock, and starts
// again at the live edge as at any attach: no other request can take it in
// between. Otherwise the stream detaches.
func (r *ring) release(rd *reader) {
	r.mu.Lock()
	if r.owner != rd {
		r.mu.Unlock()
		return
	}
	if heir := r.heir; heir != nil {
		r.heir, r.owner = nil, heir
		r.freshLocked()
		r.mu.Unlock()
		close(heir.handed)
		return
	}
	r.owner = nil
	r.detachLocked() // in the same step: no request sees an owner gone and the slot still taken
	r.mu.Unlock()
}

// takeoverWait bounds how long a takeover waits for the old stream to end.
var takeoverWait = 2 * time.Second

// takeOver lets the stream of connection c replace the attached one when
// both connections belong to the same app, no takeover is under way and none
// started within takeoverGap. Once the uids agree it reserves the slot for c
// and starts the brake, under the ring's lock, then closes the old
// connection; the old stream's release hands it the slot (release). It
// returns the new stream's hold on the slot, or nil.
func (r *ring) takeOver(c conn) *reader {
	r.mu.Lock()
	old, busy := r.owner, r.heir != nil || r.braked()
	r.mu.Unlock()
	if old == nil || busy {
		return nil
	}
	uids := lookUIDs(old.conn, c)
	if uids[0] < 0 || uids[0] != uids[1] {
		return nil
	}
	rd := newReader(c)
	r.mu.Lock()
	if r.owner == nil && r.heir == nil { // the old stream ended during the look: a plain attach
		r.mu.Unlock()
		return r.attachAs(c)
	}
	if r.owner != old || r.heir != nil || r.braked() { // another one came first
		r.mu.Unlock()
		return nil
	}
	r.heir = rd
	r.lastTakeover = time.Now()
	r.mu.Unlock()
	old.giveWay()
	timer := time.NewTimer(takeoverWait)
	defer timer.Stop()
	select {
	case <-rd.handed:
	case <-timer.C:
		r.mu.Lock()
		if r.heir == rd { // the old stream did not end in time: no takeover
			r.heir = nil
			r.mu.Unlock()
			return nil
		}
		r.mu.Unlock() // handed over just now
	}
	r.mu.Lock()
	r.stats.takeovers++
	r.mu.Unlock()
	log.Printf("a new stream from the same app (uid %d) took over from the attached one", uids[1])
	return rd
}

// braked: a takeover started within takeoverGap. Called with r.mu held.
func (r *ring) braked() bool {
	return !r.lastTakeover.IsZero() && time.Since(r.lastTakeover) < takeoverGap
}
