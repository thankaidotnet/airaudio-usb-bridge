package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakeTables points procNet at a fake /proc/net and returns a function that
// enters a client port with its uid, in tcp or, as a dual-stack socket
// (::ffff:127.0.0.1), in tcp6. The server's side of each connection is
// entered too, with uid 0, as the kernel lists it.
func fakeTables(t *testing.T, server int) func(port, uid int, six bool) {
	return newFakeTable(t, server).enter
}

type fakeTable struct {
	t      *testing.T
	dir    string
	server int
	mu     sync.Mutex
	v4, v6 string
	n      int
}

const tableHead = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

func newFakeTable(t *testing.T, server int) *fakeTable {
	f := &fakeTable{t: t, dir: t.TempDir(), server: server, v4: tableHead, v6: tableHead}
	saved := procNet
	procNet = f.dir
	t.Cleanup(func() { procNet = saved })
	f.write()
	return f
}

func (f *fakeTable) line(local, remote, state string, uid int) string {
	f.n++
	return fmt.Sprintf("%4d: %s %s %s 00000000:00000000 00:00000000 00000000 %5d        0 %d 1 0000000000000000 20 4 30 10 -1\n", f.n, local, remote, state, uid, 1000+f.n)
}

func (f *fakeTable) write() {
	must(f.t, os.WriteFile(filepath.Join(f.dir, "tcp"), []byte(f.v4), 0o600))
	must(f.t, os.WriteFile(filepath.Join(f.dir, "tcp6"), []byte(f.v6), 0o600))
}

func (f *fakeTable) enter(port, uid int, six bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	srv := fmt.Sprintf("0100007F:%04X", f.server)
	if six {
		f.v6 += f.line(fmt.Sprintf("0000000000000000FFFF00000100007F:%04X", port), fmt.Sprintf("0000000000000000FFFF00000100007F:%04X", f.server), "01", uid)
	} else {
		f.v4 += f.line(fmt.Sprintf("0100007F:%04X", port), srv, "01", uid)
	}
	f.v4 += f.line(srv, fmt.Sprintf("0100007F:%04X", port), "01", 0)
	f.write()
}

// stale enters a TIME_WAIT line (uid 0) of an older connection from the same
// client port to another server port, ahead of what follows.
func (f *fakeTable) stale(port int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.v4 += f.line(fmt.Sprintf("0100007F:%04X", port), "0100007F:1F90", "06", 0)
	f.write()
}

type pcmStream struct {
	conn net.Conn
	res  *http.Response
}

// openStream opens /v1/pcm?rate=48000 from a connection whose port is first
// entered in the fake table with uid (uid < 0: not entered).
func openStream(t *testing.T, base string, enter func(int, int, bool), uid int, six bool) pcmStream {
	t.Helper()
	addr := strings.TrimPrefix(base, "http://")
	conn, err := net.Dial("tcp4", addr)
	must(t, err)
	t.Cleanup(func() { conn.Close() })
	if uid >= 0 {
		enter(conn.LocalAddr().(*net.TCPAddr).Port, uid, six)
	}
	fmt.Fprintf(conn, "GET /v1/pcm?rate=48000 HTTP/1.1\r\nHost: %s\r\n\r\n", addr)
	req, _ := http.NewRequest("GET", base+"/v1/pcm?rate=48000", nil)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	res, err := http.ReadResponse(bufio.NewReader(conn), req)
	must(t, err)
	conn.SetReadDeadline(time.Time{})
	return pcmStream{conn, res}
}

// openStreamWith opens /v1/pcm?rate=48000, first calling before (if not nil)
// with the connection's client port.
func openStreamWith(t *testing.T, base string, before func(port int)) pcmStream {
	t.Helper()
	return openStream(t, base, func(port, uid int, six bool) {
		if before != nil {
			before(port)
		}
	}, 0, false)
}

// read takes n bytes of the stream's sound.
func (s pcmStream) read(t *testing.T, n int) []byte {
	t.Helper()
	s.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	b := make([]byte, n)
	_, err := io.ReadFull(s.res.Body, b)
	must(t, err)
	return b
}

// ended: the server closed the stream within d.
func (s pcmStream) ended(d time.Duration) bool {
	s.conn.SetReadDeadline(time.Now().Add(d))
	_, err := io.Copy(io.Discard, s.res.Body)
	return err == nil || !isTimeout(err)
}

func isTimeout(err error) bool {
	ne, ok := err.(net.Error)
	return ok && ne.Timeout()
}

func serverPort(base string) int {
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(base, "http://"))
	p, _ := strconv.Atoi(port)
	return p
}

// The socket tables: the client's end is the established line whose local
// address is the client's and whose remote address is the server's own, in
// tcp and as a dual-stack socket in tcp6. Not the server's end (uid 0), not a
// TIME_WAIT line of an older connection from the same port (uid 0, listed
// first), not a socket of another app on the same port to another server, not
// a line in CLOSE_WAIT; two candidate lines, also one in each table, or none:
// not told. A table that never answers is given up on after 100 ms.
func TestScanTable(t *testing.T) {
	const (
		listen      = "   0: 0100007F:B7A0 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0000000000000000 100 0 0 10 0\n"
		server      = "   1: 0100007F:B7A0 0100007F:D431 01 00000000:00000000 00:00000000 00000000     0        0 2 1 0000000000000000 20 4 30 10 -1\n"
		client      = "   2: 0100007F:D431 0100007F:B7A0 01 00000000:00000000 00:00000000 00000000 10199        0 3 1 0000000000000000 20 4 30 10 -1\n"
		timeWait    = "   3: 0100007F:D431 0100007F:1F90 06 00000000:00000000 00:00000000 00000000     0        0 0 3 0000000000000000 20 4 30 10 -1\n"
		otherServer = "   4: 0100007F:D431 0100007F:0050 01 00000000:00000000 00:00000000 00000000 10300        0 5 1 0000000000000000 20 4 30 10 -1\n"
		closeWait   = "   5: 0100007F:D431 0100007F:B7A0 08 00000000:00000000 00:00000000 00000000 10400        0 6 1 0000000000000000 20 4 30 10 -1\n"
		twin        = "   6: 0100007F:D431 0100007F:B7A0 01 00000000:00000000 00:00000000 00000000 10500        0 7 1 0000000000000000 20 4 30 10 -1\n"
		otherIP     = "   8: 0100007F:D431 0200007F:B7A0 01 00000000:00000000 00:00000000 00000000 10700        0 9 1 0000000000000000 20 4 30 10 -1\n"
		short       = "   7: 0100007F:D431 0100007F:B7A0 01 00000000:00000000\n"
		six         = "   0: 0000000000000000FFFF00000100007F:E001 0000000000000000FFFF00000100007F:B7A0 01 00000000:00000000 00:00000000 00000000 10250        0 4 1 0000000000000000 20 4 30 10 -1\n"
		sixTwin     = "   1: 0000000000000000FFFF00000100007F:D431 0000000000000000FFFF00000100007F:B7A0 01 00000000:00000000 00:00000000 00000000 10600        0 8 1 0000000000000000 20 4 30 10 -1\n"
	)
	const srv = "127.0.0.1:47008" // 0xB7A0
	look := func(table, client string) int {
		e, ok := parseEnds(conn{client, srv})
		if !ok {
			return -2
		}
		uids, n := []int{0}, []int{0}
		scanTable([]byte(table), []sockEnds{e}, uids, n)
		if n[0] != 1 {
			return -1
		}
		return uids[0]
	}
	for _, tc := range []struct {
		name, table, client string
		want                int
	}{
		{"the client's end", tableHead + listen + server + client, "127.0.0.1:54321", 10199},
		{"a TIME_WAIT line first", tableHead + timeWait + client + short, "127.0.0.1:54321", 10199},
		{"another app's socket to another server first", tableHead + otherServer + closeWait + client, "127.0.0.1:54321", 10199},
		{"only lines that are not it", tableHead + listen + server + timeWait + otherServer + closeWait, "127.0.0.1:54321", -1},
		{"two candidates", tableHead + client + twin, "127.0.0.1:54321", -1},
		{"the server's port on another address first", tableHead + otherIP + client, "127.0.0.1:54321", 10199},
		{"only the server's port on another address", tableHead + otherIP, "127.0.0.1:54321", -1},
		{"the server's end is no client", tableHead + server, srv, -1},
		{"dual stack in tcp6", tableHead + six, "127.0.0.1:57345", 10250},
		{"another address", tableHead + six, "127.0.0.2:57345", -1},
	} {
		if got := look(tc.table, tc.client); got != tc.want {
			t.Errorf("%s: uid %d, want %d", tc.name, got, tc.want)
		}
	}

	saved := procNet
	defer func() { procNet = saved }()
	procNet = filepath.Join(t.TempDir(), "none")
	if u := connUIDs(conn{"127.0.0.1:54321", srv}, conn{"garbage", srv}); u[0] != -1 || u[1] != -1 {
		t.Fatal("a lookup without tables found a uid:", u)
	}
	procNet = t.TempDir()
	must(t, os.WriteFile(filepath.Join(procNet, "tcp"), []byte(tableHead+client), 0o600))
	must(t, os.WriteFile(filepath.Join(procNet, "tcp6"), []byte(tableHead+six), 0o600))
	if u := connUIDs(conn{"127.0.0.1:54321", srv}, conn{"127.0.0.1:57345", srv}); u[0] != 10199 || u[1] != 10250 {
		t.Fatal("two connections in one look:", u)
	}
	must(t, os.WriteFile(filepath.Join(procNet, "tcp6"), []byte(tableHead+sixTwin), 0o600))
	if u := connUIDs(conn{"127.0.0.1:54321", srv}); u[0] != -1 {
		t.Fatal("a client end in both tables was told:", u)
	}
	// A table that never answers (a pipe nobody writes).
	procNet = t.TempDir()
	fifo := filepath.Join(procNet, "tcp")
	must(t, syscall.Mkfifo(fifo, 0o600))
	start := time.Now()
	got := make(chan []int, 1)
	go func() { got <- connUIDs(conn{"127.0.0.1:54321", srv}) }()
	var u []int
	select {
	case u = <-got:
	case <-time.After(time.Second):
	}
	took := time.Since(start)
	if w, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
		w.Close() // lets the left-behind lookup finish
	}
	if u == nil {
		t.Fatalf("a stuck lookup held on for more than %v", took)
	}
	if u[0] != -1 || took < uidLookupLimit || took > uidLookupLimit+200*time.Millisecond || uidLookupLimit != 100*time.Millisecond {
		t.Fatalf("a stuck lookup gave %d after %v", u[0], took)
	}
}

// The same app takes over its own stream: the old connection ends, the new
// one starts as a fresh attach and gets the source bit for bit at 48000, and
// the status counts it. The client's socket is found in tcp6 as a dual-stack
// one too.
func TestTakeoverSameApp(t *testing.T) {
	quietLog(t)
	path, source := noise(t, 10)
	ok := false
	for try := 1; try <= 3 && !ok; try++ {
		c := defaults()
		c.kind, c.path = "file", path
		base, _, _, stop := startDaemon(t, c)
		enter := fakeTables(t, serverPort(base))
		a := openStream(t, base, enter, 10199, false)
		if a.res.StatusCode != 200 {
			t.Fatal(a.res.Status)
		}
		a.read(t, 44+48000*frameBytes/2)
		b := openStream(t, base, enter, 10199, true)
		if b.res.StatusCode != 200 {
			t.Fatalf("the same app's new stream: %s", b.res.Status)
		}
		if !a.ended(2 * time.Second) {
			t.Fatal("the old stream did not end")
		}
		got := b.read(t, 44+48000*frameBytes)
		s := getStatus(t, base)
		stop()
		if !s.Client.Attached || s.Client.Takeovers != 1 || string(got[:4]) != "RIFF" {
			t.Fatalf("status %+v, the new stream starts %q", s.Client, got[:4])
		}
		if s.Stream.PaddedMS != 0 || s.Stream.LateDroppedMS != 0 || s.Stream.SkippedMS != 0 || s.Counters.SocketFramesDropped != 0 {
			t.Logf("try %d: the writer reported padding %v ms, drops %v ms, skips %v ms, socket drops %d; trying again",
				try, s.Stream.PaddedMS, s.Stream.LateDroppedMS, s.Stream.SkippedMS, s.Counters.SocketFramesDropped)
			continue
		}
		ok = true
		if !contiguous(source, got[44:]) {
			t.Error("the new stream's second is not the file's frames bit for bit")
		}
	}
	if !ok {
		t.Error("the Mac held the writer up on all three tries")
	}
}

// Another app, or one that cannot be told, gets 409, and the attached stream
// goes on.
func TestTakeoverOtherAppRefused(t *testing.T) {
	quietLog(t)
	base, _, _, stop := startDaemon(t, defaults())
	defer stop()
	enter := fakeTables(t, serverPort(base))
	a := openStream(t, base, enter, 10199, false)
	a.read(t, 44+4800*frameBytes)
	for _, uid := range []int{10200, -1} {
		b := openStream(t, base, enter, uid, false)
		if b.res.StatusCode != http.StatusConflict {
			t.Fatalf("uid %d: %s", uid, b.res.Status)
		}
		a.read(t, 4800*frameBytes) // still streaming
	}
	// HEAD while a stream is attached: 200 as before, and no takeover.
	res, err := http.Head(base + "/v1/pcm")
	must(t, err)
	res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "audio/wav" {
		t.Fatal("HEAD:", res.Status)
	}
	a.read(t, 4800*frameBytes)
	if s := getStatus(t, base); s.Client.Takeovers != 0 || !s.Client.Attached {
		t.Fatalf("%+v", s.Client)
	}
	// Neither stream can be told, as off Linux: 409, not a takeover.
	a.conn.Close()
	until(t, 2*time.Second, "detached", func() bool { return !getStatus(t, base).Client.Attached })
	x := openStream(t, base, enter, -1, false)
	y := openStream(t, base, enter, -1, false)
	if x.res.StatusCode != 200 || y.res.StatusCode != http.StatusConflict {
		t.Fatal("two streams that cannot be told:", x.res.Status, y.res.Status)
	}
}

// Two apps whose client ports also have a stale TIME_WAIT line (uid 0)
// listed first: each is told by its established line, so the second app gets
// 409 (0.5.5 took both for uid 0, and the second took over).
func TestTakeoverStaleLines(t *testing.T) {
	quietLog(t)
	base, _, _, stop := startDaemon(t, defaults())
	defer stop()
	f := newFakeTable(t, serverPort(base))
	open := func(uid int) pcmStream {
		return openStreamWith(t, base, func(port int) {
			f.stale(port)
			f.enter(port, uid, false)
		})
	}
	a := open(10199)
	b := open(10200)
	if a.res.StatusCode != 200 || b.res.StatusCode != http.StatusConflict {
		t.Fatal(a.res.Status, b.res.Status)
	}
	if s := getStatus(t, base); s.Client.Takeovers != 0 {
		t.Fatalf("%+v", s.Client)
	}
}

// The tables are read only when a second stream is asked for while one is
// attached: with tables that never answer, an attach answers at once, and the
// second stream gets 409 after the look's bound. An attached stream whose
// app could not have been told when it attached (no line yet) can still be
// taken over once its line is there (0.5.5 looked once, at the attach).
func TestTakeoverLooksOnlyWhenNeeded(t *testing.T) {
	quietLog(t)
	base, _, _, stop := startDaemon(t, defaults())
	defer stop()
	dir := t.TempDir()
	saved := procNet
	procNet = dir
	defer func() { procNet = saved }()
	fifo := filepath.Join(dir, "tcp")
	must(t, syscall.Mkfifo(fifo, 0o600))
	defer func() { // lets left-behind lookups finish
		for i := 0; i < 4; i++ {
			if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				w.Close()
			}
		}
	}()
	start := time.Now()
	a := openStreamWith(t, base, nil)
	if took := time.Since(start); a.res.StatusCode != 200 || took > 50*time.Millisecond {
		t.Fatalf("attach: %s after %v", a.res.Status, took)
	}
	start = time.Now()
	b := openStreamWith(t, base, nil)
	if took := time.Since(start); b.res.StatusCode != http.StatusConflict || took < uidLookupLimit {
		t.Fatalf("a second stream with tables that never answer: %s after %v", b.res.Status, took)
	}
	a.read(t, 44+4800*frameBytes)
	// Now tables that answer; the attached stream's line comes only now.
	f := newFakeTable(t, serverPort(base))
	f.enter(a.conn.LocalAddr().(*net.TCPAddr).Port, 10199, false)
	c := openStream(t, base, f.enter, 10199, false)
	if c.res.StatusCode != 200 || !a.ended(2*time.Second) {
		t.Fatal("the same app after its line came:", c.res.Status)
	}
}

// waitGiveWay waits until rd is told to give way, at most 2 s.
func waitGiveWay(t *testing.T, rd *reader) {
	t.Helper()
	select {
	case <-rd.stop:
	case <-time.After(2 * time.Second):
		t.Fatal("the old stream was not told to give way")
	}
}

// The ring's side of a takeover: the new stream waits until the old one has
// ended, however long that takes within takeoverWait, and while it waits the
// slot is reserved for it: neither a plain attach nor another takeover gets
// it, and it never counts as free. The old stream's release hands it over
// under the lock. A stream that never ends: no takeover, the reservation is
// dropped, and the slot frees as usual when it ends at last.
func TestTakeoverWaitsForOld(t *testing.T) {
	quietLog(t)
	f := newFakeTable(t, 47008)
	for port, uid := range map[int]int{1001: 7, 1002: 7, 1003: 7, 1004: 7, 1009: 8} {
		f.enter(port, uid, false)
	}
	on := func(port int) conn { return conn{fmt.Sprintf("127.0.0.1:%d", port), "127.0.0.1:47008"} }
	savedGap := takeoverGap
	takeoverGap = 0
	defer func() { takeoverGap = savedGap }()
	var looks atomic.Int32
	savedLook := lookUIDs
	lookUIDs = func(c ...conn) []int { looks.Add(1); return savedLook(c...) }
	defer func() { lookUIDs = savedLook }()
	r := newRing(1920)
	old := r.attachAs(on(1001))
	got := make(chan *reader, 1)
	go func() { got <- r.takeOver(on(1002)) }()
	waitGiveWay(t, old)
	time.Sleep(100 * time.Millisecond) // the old stream is slow to end
	select {
	case rd := <-got:
		t.Fatalf("the takeover went ahead before the old stream ended: %v", rd)
	default:
	}
	looked := looks.Load()
	if r.attachAs(on(1999)) != nil || r.takeOver(on(1003)) != nil || r.snapshot().client != attached || looks.Load() != looked {
		t.Fatal("the reserved slot was taken, counted as free, or looked up for, while the old stream ended")
	}
	r.put(make([]frame, 500)) // sound waiting when the old stream ends
	r.release(old)
	rd := <-got
	if rd == nil || r.owner != rd || r.heir != nil || r.snapshot().client != attached || r.stats.takeovers != 1 {
		t.Fatal("no takeover after the old stream ended")
	}
	if r.pending() != 0 { // the new stream starts at the live edge, as at any attach
		t.Fatalf("%d frames waiting for the new stream", r.pending())
	}
	r.release(rd)
	if r.owner != nil || r.snapshot().client != detached {
		t.Fatal("the owner was kept after release")
	}

	saved := takeoverWait
	takeoverWait = 50 * time.Millisecond
	defer func() { takeoverWait = saved }()
	stuck := r.attachAs(on(1003))
	if r.takeOver(on(1004)) != nil || r.heir != nil || r.takeOver(on(1009)) != nil || r.takeOver(on(1999)) != nil {
		t.Fatal("a takeover from a stream that never ends, from another uid, or from one not listed")
	}
	r.release(stuck)
	if r.owner != nil || r.snapshot().client != detached || r.stats.takeovers != 1 {
		t.Fatal("the stuck stream's end did not free the slot")
	}
}

// Two takeovers of the same app that both looked at the tables before
// either reserved the slot: the first to reserve gets it, the other gets
// nothing at once (it does not wait out takeoverWait behind the first).
func TestTakeoverRaceOfTwo(t *testing.T) {
	quietLog(t)
	savedGap, savedWait, savedLook := takeoverGap, takeoverWait, lookUIDs
	takeoverGap, takeoverWait = 0, time.Second
	arrived := make(chan struct{}, 2)
	both := make(chan struct{})
	lookUIDs = func(...conn) []int {
		arrived <- struct{}{}
		<-both
		return []int{7, 7}
	}
	defer func() { takeoverGap, takeoverWait, lookUIDs = savedGap, savedWait, savedLook }()
	r := newRing(1920)
	old := r.attachAs(conn{"127.0.0.1:1001", "127.0.0.1:47008"})
	type result struct {
		rd   *reader
		took time.Duration
	}
	got := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			start := time.Now()
			rd := r.takeOver(conn{"127.0.0.1:1002", "127.0.0.1:47008"})
			got <- result{rd, time.Since(start)}
		}()
	}
	<-arrived
	<-arrived
	close(both)
	first := <-got // the loser, at once
	if first.rd != nil || first.took > 300*time.Millisecond {
		t.Fatalf("the second takeover: %v after %v", first.rd, first.took)
	}
	waitGiveWay(t, old)
	r.release(old)
	if second := <-got; second.rd == nil || r.owner != second.rd {
		t.Fatal("the first takeover did not get the slot")
	}
}

// The old stream ends while the takeover looks at the tables: the new one
// attaches as at any attach (no 409, no takeover counted).
func TestTakeoverOldEndsDuringLook(t *testing.T) {
	quietLog(t)
	savedLook := lookUIDs
	defer func() { lookUIDs = savedLook }()
	r := newRing(1920)
	old := r.attachAs(conn{"127.0.0.1:1001", "127.0.0.1:47008"})
	lookUIDs = func(...conn) []int {
		r.release(old)
		return []int{7, 7}
	}
	rd := r.takeOver(conn{"127.0.0.1:1002", "127.0.0.1:47008"})
	if rd == nil || r.owner != rd || r.snapshot().client != attached || r.stats.takeovers != 0 {
		t.Fatalf("after the old stream ended during the look: %v, %d takeovers", rd, r.stats.takeovers)
	}

	// The old stream ends and another attaches during the look: that one
	// keeps the slot, and the takeover gets nothing, at once.
	savedWait := takeoverWait
	takeoverWait = 5 * time.Second
	defer func() { takeoverWait = savedWait }()
	r = newRing(1920)
	old = r.attachAs(conn{"127.0.0.1:1001", "127.0.0.1:47008"})
	var other *reader
	lookUIDs = func(...conn) []int {
		r.release(old)
		other = r.attachAs(conn{"127.0.0.1:1003", "127.0.0.1:47008"})
		return []int{7, 7}
	}
	start := time.Now()
	if rd := r.takeOver(conn{"127.0.0.1:1002", "127.0.0.1:47008"}); rd != nil || other == nil || r.owner != other || r.heir != nil || time.Since(start) > time.Second {
		t.Fatalf("another stream attached during the look: takeover %v after %v, owner %v", rd, time.Since(start), r.owner)
	}
}

// A takeover that failed (its old stream did not end) while another one of
// the same app looked at the tables: the brake it set still holds when the
// other has looked, and the other gets nothing, at once.
func TestTakeoverBrakeHoldsAfterLook(t *testing.T) {
	quietLog(t)
	savedWait, savedLook := takeoverWait, lookUIDs
	defer func() { takeoverWait, lookUIDs = savedWait, savedLook }()
	takeoverWait = 50 * time.Millisecond
	r := newRing(1920)
	r.attachAs(conn{"127.0.0.1:1001", "127.0.0.1:47008"}) // never ends
	looking, goOn := make(chan struct{}), make(chan struct{})
	lookUIDs = func(c ...conn) []int {
		if c[1].client == "127.0.0.1:1003" {
			close(looking)
			<-goOn
		}
		return []int{7, 7}
	}
	got := make(chan *reader, 1)
	go func() { got <- r.takeOver(conn{"127.0.0.1:1003", "127.0.0.1:47008"}) }()
	<-looking
	if r.takeOver(conn{"127.0.0.1:1002", "127.0.0.1:47008"}) != nil || r.heir != nil {
		t.Fatal("a takeover from a stream that never ends")
	}
	takeoverWait = 5 * time.Second
	start := time.Now()
	close(goOn)
	if rd := <-got; rd != nil || time.Since(start) > time.Second {
		t.Fatalf("a takeover inside the brake: %v after %v", rd, time.Since(start))
	}
}

// A takeover while the source pauses: the new stream gets the silence that
// fills the pause.
func TestTakeoverDuringPause(t *testing.T) {
	quietLog(t)
	path, _ := noise(t, 1)
	c := defaults()
	c.kind, c.path = "file", path
	base, _, _, stop := startDaemon(t, c)
	defer stop()
	enter := fakeTables(t, serverPort(base))
	a := openStream(t, base, enter, 10199, false)
	a.read(t, 44)
	time.Sleep(1500 * time.Millisecond) // the file has ended: the writer pads
	b := openStream(t, base, enter, 10199, false)
	if b.res.StatusCode != 200 || !a.ended(2*time.Second) {
		t.Fatalf("takeover during a pause: %s", b.res.Status)
	}
	got := b.read(t, 44+4800*frameBytes)
	for i, v := range got[44:] {
		if v != 0 {
			t.Fatalf("byte %d of the silence is %d", i, v)
		}
	}
}

// At most one takeover a second: a second one right after the first gets 409
// and the first one's stream goes on; a second later a takeover works again.
// Six streams of the same app at once make one takeover at the most (0.5.5:
// five, each a fresh attach with its gap).
func TestTakeoverAtMostOneASecond(t *testing.T) {
	quietLog(t)
	base, _, _, stop := startDaemon(t, defaults())
	defer stop()
	enter := fakeTables(t, serverPort(base))
	if takeoverGap != time.Second || takeoverWait != 2*time.Second {
		t.Fatal("takeover gap", takeoverGap, "wait", takeoverWait)
	}
	a := openStream(t, base, enter, 10199, false)
	b := openStream(t, base, enter, 10199, false)
	c := openStream(t, base, enter, 10199, false)
	if a.res.StatusCode != 200 || b.res.StatusCode != 200 || c.res.StatusCode != http.StatusConflict || !a.ended(2*time.Second) {
		t.Fatal(a.res.Status, b.res.Status, c.res.Status)
	}
	b.read(t, 44+4800*frameBytes)
	time.Sleep(1100 * time.Millisecond)
	d := openStream(t, base, enter, 10199, false)
	if d.res.StatusCode != 200 || !b.ended(2*time.Second) {
		t.Fatal("a takeover a second later:", d.res.Status)
	}
	d.read(t, 44+4800*frameBytes)
	if s := getStatus(t, base); s.Client.Takeovers != 2 || !s.Client.Attached {
		t.Fatalf("%+v", s.Client)
	}

	time.Sleep(1100 * time.Millisecond)
	addr := strings.TrimPrefix(base, "http://")
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		cn, err := net.Dial("tcp4", addr)
		must(t, err)
		t.Cleanup(func() { cn.Close() })
		enter(cn.LocalAddr().(*net.TCPAddr).Port, 10199, false)
		wg.Add(1)
		go func() {
			defer wg.Done()
			fmt.Fprintf(cn, "GET /v1/pcm?rate=48000 HTTP/1.1\r\nHost: %s\r\n\r\n", addr)
			req, _ := http.NewRequest("GET", base+"/v1/pcm?rate=48000", nil)
			cn.SetReadDeadline(time.Now().Add(5 * time.Second))
			if res, err := http.ReadResponse(bufio.NewReader(cn), req); err == nil {
				codes[i] = res.StatusCode
			}
		}()
	}
	wg.Wait()
	won := 0
	for _, code := range codes {
		if code == 200 {
			won++
		}
	}
	if s := getStatus(t, base); won > 1 || s.Client.Takeovers > 3 {
		t.Fatalf("six at once: %v, %d takeovers in all", codes, s.Client.Takeovers)
	}
}

// With "Play on this phone" on, a takeover leaves the player alone: the same
// player keeps getting sound.
func TestTakeoverLeavesPlayer(t *testing.T) {
	quietLog(t)
	_, jar := fakePlayer(t, "play")
	c := defaults()
	c.monitor, c.monitorJar = "on", jar
	base, mon, _, stop := startDaemon(t, c)
	defer stop()
	until(t, 5*time.Second, "playing", func() bool { return getStatus(t, base).Monitor.State == "playing" })
	pid := mon.running()
	enter := fakeTables(t, serverPort(base))
	a := openStream(t, base, enter, 10199, false)
	a.read(t, 44+4800*frameBytes)
	before := mon.sent.Load()
	b := openStream(t, base, enter, 10199, false)
	if b.res.StatusCode != 200 || !a.ended(2*time.Second) {
		t.Fatal(b.res.Status)
	}
	b.read(t, 44+24000*frameBytes)
	if mon.running() != pid || mon.sent.Load()-before < 20000 || getStatus(t, base).Monitor.Restarts != 0 {
		t.Fatalf("player %d then %d, %d frames sent since", pid, mon.running(), mon.sent.Load()-before)
	}
}

// Strangers (uids not in the table) hammer GET while the same app changes
// over 30 times as fast as the brake allows here (none): every changeover
// gets the stream, no stranger ever does, and the slot never counts as free
// in between (0.5.6 freed it between the old stream's end and the new one's
// attach: a stranger took it up to 12 times in 100 changeovers). Run it with
// -race -count=50.
func TestTakeoverStrangerNeverWins(t *testing.T) {
	quietLog(t)
	saved := takeoverGap
	takeoverGap = 0
	defer func() { takeoverGap = saved }()
	base, _, _, stop := startDaemon(t, defaults())
	defer stop()
	enter := fakeTables(t, serverPort(base))
	addr := strings.TrimPrefix(base, "http://")
	cur := openStream(t, base, enter, 10199, false)
	var wins, tries atomic.Int64
	var halt atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !halt.Load() {
				c, err := net.Dial("tcp4", addr)
				if err != nil {
					time.Sleep(time.Millisecond)
					continue
				}
				c.(*net.TCPConn).SetLinger(0) // closed with a reset: no TIME_WAIT piles up over 50 runs
				fmt.Fprintf(c, "GET /v1/pcm?rate=48000 HTTP/1.1\r\nHost: %s\r\n\r\n", addr)
				req, _ := http.NewRequest("GET", base+"/v1/pcm?rate=48000", nil)
				c.SetReadDeadline(time.Now().Add(3 * time.Second))
				res, err := http.ReadResponse(bufio.NewReader(c), req)
				tries.Add(1)
				if err == nil && res.StatusCode == 200 {
					wins.Add(1)
				}
				c.Close()
				time.Sleep(time.Millisecond)
			}
		}()
	}
	// On every way out, the strangers stop first, before the daemon and the
	// variables they reach are put back.
	defer func() {
		halt.Store(true)
		wg.Wait()
	}()
	refused := 0
	for i := 0; i < 30; i++ {
		n := openStream(t, base, enter, 10199, i%2 == 0)
		if n.res.StatusCode != 200 {
			refused++
			n.conn.Close()
			continue
		}
		if !cur.ended(2 * time.Second) {
			t.Fatal("the old stream did not end")
		}
		cur = n
		time.Sleep(2 * time.Millisecond) // the strangers' turn
	}
	halt.Store(true)
	wg.Wait()
	s := getStatus(t, base)
	t.Logf("strangers: %d tries", tries.Load())
	if wins.Load() != 0 || refused != 0 || s.Client.Takeovers != 30 || !s.Client.Attached || tries.Load() < 30 {
		t.Fatalf("strangers won %d of %d tries; %d changeovers refused; %d takeovers", wins.Load(), tries.Load(), refused, s.Client.Takeovers)
	}
}

// A stream's end frees the slot in one step under the ring's lock: no other
// request ever sees the slot without an owner and still taken (it would get
// 409 although the slot is free a moment later). An observer takes the lock
// over and over while streams attach and end.
func TestReleaseFreesInOneStep(t *testing.T) {
	r := newRing(1920)
	done := make(chan struct{})
	var seen atomic.Int32
	go func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			r.mu.Lock()
			if r.owner == nil && r.heir == nil && r.stats.client == attached {
				seen.Add(1)
			}
			r.mu.Unlock()
		}
	}()
	for i := 0; i < 20000 && seen.Load() == 0; i++ {
		rd := r.attachAs(conn{"127.0.0.1:1001", "127.0.0.1:47008"})
		if rd == nil {
			close(done)
			t.Fatal("the slot was not free after the stream before it ended")
		}
		r.release(rd)
	}
	close(done)
	if n := seen.Load(); n != 0 {
		t.Fatalf("the slot was seen without an owner and still taken (%d times)", n)
	}
}
