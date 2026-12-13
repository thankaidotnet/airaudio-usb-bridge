package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

type liveServer struct {
	url    string
	client *http.Client
	ring   *ring
}

func startServer(t *testing.T, receiveBuffer int) *liveServer {
	t.Helper()
	l, err := listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := newRing(1920)
	srv := &http.Server{Handler: &endpoint{r, 48000, newFilter(48000, 44100)}}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	dialer := net.Dialer{}
	if receiveBuffer != 0 {
		dialer.Control = func(_, _ string, raw syscall.RawConn) error {
			var sockErr error
			err := raw.Control(func(fd uintptr) {
				sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, receiveBuffer)
			})
			return errors.Join(err, sockErr)
		}
	}
	tr := &http.Transport{DialContext: dialer.DialContext}
	t.Cleanup(tr.CloseIdleConnections)
	return &liveServer{"http://" + l.Addr().String() + "/v1/pcm", &http.Client{Transport: tr, Timeout: 6 * time.Second}, r}
}

func (s *liveServer) request(t *testing.T, method, query string, want int) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, s.url+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != want {
		resp.Body.Close()
		t.Fatalf("%s %s: %d want %d", method, query, resp.StatusCode, want)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func checkHeader(t *testing.T, resp *http.Response, rate int) {
	t.Helper()
	if resp.Header.Get("Content-Type") != "audio/wav" || resp.Header.Get("Cache-Control") != "no-store" ||
		resp.ContentLength != -1 || resp.Header.Get("Content-Length") != "" || resp.Close ||
		!slices.Equal(resp.TransferEncoding, []string{"chunked"}) || resp.Proto != "HTTP/1.1" {
		t.Fatal(resp.Header, resp.TransferEncoding, resp.ContentLength, resp.Proto, resp.Close)
	}
	var h [44]byte
	if _, err := io.ReadFull(resp.Body, h[:]); err != nil {
		t.Fatal(err)
	}
	if h != wavHeader(rate) {
		t.Fatalf("unexpected header %x", h)
	}
}

func TestHTTPContract(t *testing.T) {
	s := startServer(t, 0)
	c := defaults()
	c.kind = "tone"
	go capture(t.Context(), s.ring, c.open, false, 0)
	s.request(t, "HEAD", "", 200).Body.Close()
	for _, q := range []string{"?rate=22050", "?rate=abc", "?rate=", "?rate=44100&rate=48000"} {
		s.request(t, "GET", q, 406).Body.Close()
	}
	first := s.request(t, "GET", "", 200)
	checkHeader(t, first, 44100)
	s.request(t, "GET", "", 409).Body.Close()
	s.request(t, "HEAD", "", 200).Body.Close()
	buf := make([]byte, 1764)
	if _, err := io.ReadFull(first.Body, buf); err != nil || bytes.Equal(buf, make([]byte, len(buf))) {
		t.Fatalf("no tone: %v", err)
	}
	first.Body.Close()
	for i := range 10 {
		start := time.Now()
		for {
			resp, err := s.client.Get(s.url + "?rate=48000")
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode == 200 {
				checkHeader(t, resp, 48000)
				resp.Body.Close()
				break
			}
			resp.Body.Close()
			if resp.StatusCode != 409 || time.Since(start) > 100*time.Millisecond {
				t.Fatalf("reconnect %d: %d after %s", i, resp.StatusCode, time.Since(start))
			}
			time.Sleep(time.Millisecond)
		}
	}
	if l, err := listen("0.0.0.0:0"); err == nil {
		l.Close()
		t.Fatal("accepted wildcard listen")
	}
}

type readEvent struct {
	f   frame
	err error
}
type interruptedSource struct {
	ctx    context.Context
	reads  chan readEvent
	closes *atomic.Int32
}

func (s interruptedSource) Format() format { return format{rate: 48000, period: 240} }
func (s interruptedSource) Close() error   { s.closes.Add(1); return nil }
func (s interruptedSource) ReadFrames(dst []frame) (int, error) {
	select {
	case <-s.ctx.Done():
		return 0, s.ctx.Err()
	case e := <-s.reads:
		if e.err != nil {
			return 0, e.err
		}
		for i := range dst {
			dst[i] = e.f
		}
		return len(dst), nil
	}
}

func TestSilenceAndSourceRecovery(t *testing.T) {
	s := startServer(t, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan readEvent)
	var opens, closes atomic.Int32
	go capture(ctx, s.ring, func() (source, error) {
		opens.Add(1)
		return interruptedSource{ctx, events, &closes}, nil
	}, false, 0)
	resp := s.request(t, "GET", "?rate=48000", 200)
	checkHeader(t, resp, 48000)
	buf := make([]byte, 4800*4)
	start := time.Now()
	if _, err := io.ReadFull(resp.Body, buf); err != nil || !bytes.Equal(buf, make([]byte, len(buf))) {
		t.Fatalf("idle source: %v", err)
	}
	if d := time.Since(start); d < 90*time.Millisecond || d > time.Second {
		t.Fatalf("100ms of silence took %v", d)
	}

	readMarker := func(v int16) {
		t.Helper()
		var b [4]byte
		for range 48000 {
			if _, err := io.ReadFull(resp.Body, b[:]); err != nil {
				t.Fatal(err)
			}
			if int16(binary.LittleEndian.Uint16(b[:])) == v && int16(binary.LittleEndian.Uint16(b[2:])) == -v {
				return
			}
		}
		t.Fatal("audio did not resume", v)
	}
	events <- readEvent{f: frame{77, -77}}
	readMarker(77)
	events <- readEvent{err: errOverrun}
	time.Sleep(10 * time.Millisecond) // the next period at its time: one right after 77 would be ahead of real time, and dropped
	events <- readEvent{f: frame{88, -88}}
	readMarker(88)
	if opens.Load() != 1 || s.ring.snapshot().overruns != 1 {
		t.Fatal(opens.Load(), s.ring.snapshot())
	}

	events <- readEvent{err: errors.New("card unplugged")}
	start = time.Now()
	// Read through the remainder of marker 88 and check digital silence.
	if _, err := io.ReadFull(resp.Body, buf); err != nil || !bytes.Equal(buf[960:], make([]byte, len(buf)-960)) {
		t.Fatalf("unplug: %v", err)
	}
	if s.ring.snapshot().source != absent || closes.Load() != 1 {
		t.Fatalf("source did not close: %v", s.ring.snapshot())
	}
	select {
	case events <- readEvent{f: frame{99, -99}}:
	case <-time.After(time.Second):
		t.Fatal("source was not reopened")
	}
	readMarker(99)
	if d := time.Since(start); d < 490*time.Millisecond || d > time.Second || opens.Load() != 2 {
		t.Fatal("reopen", d, opens.Load())
	}
}

func TestStalledReader(t *testing.T) {
	// Ask for a small peer window. macOS can enlarge this on loopback.
	s := startServer(t, 4096)
	epoch := time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		frames := make([]frame, 240)
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				ms := int16(now.Sub(epoch).Milliseconds() + 1)
				for i := range frames {
					frames[i] = frame{ms, -ms}
				}
				s.ring.put(frames)
			}
		}
	}()
	resp := s.request(t, "GET", "?rate=48000", 200)
	checkHeader(t, resp, 48000)
	var period [240 * frameBytes]byte
	readStamp := func() time.Duration {
		t.Helper()
		if _, err := io.ReadFull(resp.Body, period[:]); err != nil {
			t.Fatal(err)
		}
		left := int16(binary.LittleEndian.Uint16(period[:]))
		right := int16(binary.LittleEndian.Uint16(period[2:]))
		if left != -right {
			t.Fatalf("corrupt stereo frame %d %d", left, right)
		}
		return time.Duration(int(left)-1) * time.Millisecond
	}
	readStamp()
	heap := func() int64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	before := heap()
	time.Sleep(2 * time.Second)
	growth := heap() - before
	resumed := time.Now()
	first := time.Since(epoch) - readStamp()
	if growth > 128*1024 {
		t.Fatalf("retained heap grew by %d bytes", growth)
	}
	st := s.ring.snapshot()
	if st.in-st.out-st.dropped > 1920 {
		t.Fatal("stall was not shedding audio", st)
	}
	// Bound the stale prefix by the bytes already accepted and one ring.
	limit := int(st.out-st.socketDropped) + 1920 + 240
	count := 240
	for ; count < limit; count += 240 {
		stamp := readStamp()
		if stamp >= resumed.Sub(epoch) && time.Since(epoch)-stamp < 40*time.Millisecond {
			break
		}
	}
	elapsed := time.Since(resumed)
	t.Logf("pause=2s first_frame_age=%v frames_before_live=%d drain_time=%s retained_heap_delta=%d B socket_drops=%d", first.Round(time.Millisecond), count, elapsed.Round(time.Millisecond), growth, st.socketDropped)
	if count >= limit || elapsed > 400*time.Millisecond {
		t.Fatal("failed to reach live audio after draining the accepted prefix")
	}
}

func TestBackpressurePreservesChunkFraming(t *testing.T) {
	var wire bytes.Buffer
	budget := 0
	w := chunkWriter{scratch: make([]byte, 0, 128), try: func(b []byte) (int, error) {
		n := min(budget, len(b))
		budget -= n
		return wire.Write(b[:n])
	}}
	send := func(f frame, capacity int, want bool) {
		t.Helper()
		budget = capacity
		sent, err := w.send([]frame{f})
		if err != nil || sent != want {
			t.Fatalf("sent=%t err=%v want=%t", sent, err, want)
		}
	}
	send(frame{1, 2}, 0, false) // Whole unsent chunk.
	send(frame{3, 4}, 5, true)  // Partial PCM payload is already on the wire.
	send(frame{5, 6}, 0, false)
	send(frame{7, 8}, 2, false) // Only part of the previous suffix fits.
	send(frame{9, 10}, 100, true)
	wire.WriteString("0\r\n\r\n")
	result, err := io.ReadAll(httputil.NewChunkedReader(&wire))
	if err != nil || !bytes.Equal(result, []byte{3, 0, 4, 0, 9, 0, 10, 0}) {
		t.Fatal(result, err)
	}
}

// Run the real file clock and stream timer on the same virtual clock so that
// scheduler jitter cannot hide a short gap or move the measured stop time.
func TestStreamCapturePeriod(t *testing.T) {
	for _, tc := range []struct {
		period int
		idle   time.Duration
	}{{240, 20 * time.Millisecond}, {959, duration(959, 48000) + 15*time.Millisecond}, {1200, 40 * time.Millisecond}, {4800, 115 * time.Millisecond}} {
		t.Run(fmt.Sprint(tc.period), func(t *testing.T) {
			c := defaults()
			c.kind, c.period, c.path = "file", tc.period, filepath.Join(t.TempDir(), "audio.raw")
			total := 4 * c.period
			sample := []byte{1, 0, 2, 0}
			if err := os.WriteFile(c.path, bytes.Repeat(sample, total), 0600); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				r := newRing(c.period)
				h := endpoint{ring: r, rate: c.rate}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				go capture(ctx, r, c.open, false, 0)
				var lastAudio time.Time
				var gap time.Duration
				var sound, inserted int
				w := chunkWriter{try: func(b []byte) (int, error) {
					data := b[bytes.IndexByte(b, '\n')+1 : len(b)-2]
					for len(data) >= frameBytes {
						switch {
						case bytes.Equal(data[:frameBytes], sample):
							sound++
							lastAudio = time.Now()
						case binary.LittleEndian.Uint32(data) != 0:
							t.Fatalf("unexpected frame %x", data[:frameBytes])
						case sound == total:
							gap = time.Since(lastAudio)
							return 0, io.EOF
						default:
							inserted++
						}
						data = data[frameBytes:]
					}
					return len(b), nil
				}}
				h.stream(ctx.Done(), c.rate, (*filter)(nil).stream(), nil, &w)
				if sound != total || inserted != 0 {
					t.Errorf("continuous file: %d/%d source frames, %d inserted zero frames", sound, total, inserted)
				}
				if gap != tc.idle {
					t.Errorf("silence after EOF: %v from last audio, want %v", gap, tc.idle)
				}
			})
		})
	}
}

func TestNegotiatedPeriodFitsRing(t *testing.T) {
	c := defaults()
	c.kind, c.period, c.path = "file", 2400, filepath.Join(t.TempDir(), "audio.raw")
	if err := os.WriteFile(c.path, make([]byte, c.period*frameBytes), 0600); err != nil {
		t.Fatal(err)
	}
	r := newRing(1920)
	capture(t.Context(), r, c.open, false, 0)
	if got := r.snapshot().in; got != 0 {
		t.Fatalf("accepted a 2400-frame source period into a 1920-frame ring: read %d", got)
	}
}

// Pause after the writer observes an empty ring, while capture keeps its 5 ms clock.
// Each period carries its sequence number so the output identifies any lost audio.
func TestStreamWriterPause(t *testing.T) {
	const period = 240
	for _, tc := range []struct {
		name          string
		pause         time.Duration
		periods, lost int
		stop          bool
	}{
		{"continuous", 20100 * time.Microsecond, 6, 0, false},
		{"ring overflow", 60100 * time.Microsecond, 14, 4, false},
		{"stops during pause", 20100 * time.Microsecond, 3, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				r := newRing(8 * period)
				go func() {
					buf := make([]frame, period)
					for id := 1; id <= tc.periods; id++ {
						if id > 1 {
							time.Sleep(5 * time.Millisecond)
						}
						for i := range buf {
							buf[i] = frame{int16(id), int16(id)}
						}
						r.put(buf)
					}
				}()

				var wire, beforeWire, beforeIn, earlyZeros int
				var resumed, firstSilence time.Time
				take := func(dst []frame) (int, uint64) {
					n, first := r.take(dst)
					if n == 0 && wire == period && resumed.IsZero() {
						beforeWire, beforeIn = wire, int(r.snapshot().in)
						time.Sleep(tc.pause)
						resumed = time.Now()
					}
					return n, first
				}
				var ids []int
				w := chunkWriter{try: func(b []byte) (int, error) {
					data := b[bytes.IndexByte(b, '\n')+1 : len(b)-2]
					if len(data) != period*frameBytes || !bytes.Equal(data, bytes.Repeat(data[:frameBytes], period)) {
						t.Fatal("incomplete or mixed period")
					}
					id := int(binary.LittleEndian.Uint16(data))
					if id == 0 && len(ids) > 0 && ids[len(ids)-1] == tc.periods {
						firstSilence = time.Now()
						cancel()
						return len(b), nil
					}
					wire += len(data) / frameBytes
					if id == 0 {
						earlyZeros += period
					} else {
						ids = append(ids, id)
						if id == tc.periods && !tc.stop {
							cancel()
						}
					}
					return len(b), nil
				}}
				h := endpoint{ring: r, rate: 48000}
				h.streamFrom(take, ctx.Done(), h.rate, (*filter)(nil).stream(), nil, &w)

				wantIDs := []int{1}
				for id := 2 + tc.lost; id <= tc.periods; id++ {
					wantIDs = append(wantIDs, id)
				}
				st := r.snapshot()
				in, out := int(st.in)-beforeIn, wire-beforeWire
				t.Logf("since pause: captured=%d wire=%d dropped=%d extra=%d", in, out, st.dropped, out+int(st.dropped)-in)
				// Silence takes the place of what the ring dropped.
				if resumed.IsZero() || earlyZeros != tc.lost*period || !slices.Equal(ids, wantIDs) ||
					int(st.dropped) != tc.lost*period || out != in {
					t.Errorf("early zero frames=%d, periods=%v want %v, drops=%d", earlyZeros, ids, wantIDs, st.dropped)
				}
				// Silence once the stream (three periods) is the wait (20 ms)
				// behind real time.
				if tc.stop && firstSilence.Sub(start) != 35*time.Millisecond {
					t.Errorf("first silence %v after the start", firstSilence.Sub(start))
				}
			})
		})
	}
}
