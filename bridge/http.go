package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"syscall"
	"time"
)

func wavHeader(rate int) [44]byte {
	var h [44]byte
	copy(h[:], "RIFF")
	binary.LittleEndian.PutUint32(h[4:], 0xffffffff)
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], 16)
	binary.LittleEndian.PutUint16(h[20:], 1)
	binary.LittleEndian.PutUint16(h[22:], 2)
	binary.LittleEndian.PutUint32(h[24:], uint32(rate))
	binary.LittleEndian.PutUint32(h[28:], uint32(rate*frameBytes))
	binary.LittleEndian.PutUint16(h[32:], frameBytes)
	binary.LittleEndian.PutUint16(h[34:], 16)
	copy(h[36:], "data")
	binary.LittleEndian.PutUint32(h[40:], 0xffffffff)
	return h
}

type endpoint struct {
	ring    *ring
	rate    int
	to44100 *filter
}

func (h *endpoint) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path != "/v1/pcm" {
		http.NotFound(w, req)
		return
	}
	switch req.Method {
	case http.MethodHead:
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	case http.MethodGet:
	default:
		w.Header().Set("Allow", "HEAD, GET")
		http.Error(w, "use GET or HEAD", http.StatusMethodNotAllowed)
		return
	}
	query, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil {
		http.Error(w, "invalid query", http.StatusNotAcceptable)
		return
	}
	rate := 44100
	if values, ok := query["rate"]; ok {
		rate = 0
		if len(values) == 1 {
			rate, _ = strconv.Atoi(values[0])
		}
	}
	if rate != 44100 && rate != h.rate {
		http.Error(w, "unsupported rate", http.StatusNotAcceptable)
		return
	}
	layout := "stereo"
	if values, ok := query["layout"]; ok {
		layout = ""
		if len(values) == 1 {
			layout = values[0]
		}
	}
	if layout != "stereo" && layout != "5.1" {
		http.Error(w, "unsupported layout", http.StatusNotAcceptable)
		return
	}
	if req.ProtoMajor != 1 || req.ProtoMinor != 1 {
		http.Error(w, "HTTP/1.1 required", http.StatusHTTPVersionNotSupported)
		return
	}
	// The slot, or a takeover of it by the same app (takeover.go).
	c := conn{client: req.RemoteAddr}
	if a, ok := req.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		c.server = a.String()
	}
	rd := h.ring.attachAs(c)
	if rd == nil {
		rd = h.ring.takeOver(c)
	}
	if rd == nil {
		http.Error(w, "client attached", http.StatusConflict)
		return
	}
	defer h.ring.release(rd)

	// A net/http ResponseWriter remembers a failed flush forever. Own the
	// chunk framing so EAGAIN can discard a whole chunk and keep streaming.
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	// The server's read and write deadlines are for requests; the stream
	// runs as long as the client reads.
	if conn.SetDeadline(time.Time{}) != nil {
		return
	}
	tcp := conn.(*net.TCPConn)
	if tcp.SetNoDelay(true) != nil || tcp.SetWriteBuffer(16*1024) != nil {
		return
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return
	}
	var up *upmix
	stereo := wavHeader(rate)
	header := stereo[:]
	if layout == "5.1" {
		up = newUpmix(rate, surround)
		wide := surroundHeader(rate)
		header = wide[:]
	}
	if _, err = fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nContent-Type: audio/wav\r\nCache-Control: no-store\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n", len(header)); err != nil {
		return
	}
	if _, err = rw.Write(header); err != nil {
		return
	}
	if _, err = io.WriteString(rw, "\r\n"); err != nil || rw.Flush() != nil {
		return
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		var b [1]byte
		_, _ = tcp.Read(b[:]) // FIN or reset also wakes an idle writer.
	}()
	// A takeover by the same app closes this connection, which ends the
	// read above and with it the stream.
	go func() {
		select {
		case <-rd.stop:
			conn.Close()
		case <-done:
		}
	}()
	var filter *filter
	if rate != h.rate {
		filter = h.to44100
	}
	writer := socketWriter(raw, chunkLimit(h.rate, rate)*up.pairs())
	h.stream(done, rate, filter.stream(), up, &writer)
}

// socketWriter writes chunks of up to most stereo pairs to the socket. It
// allocates nothing per chunk: the scratch holds the largest one.
func socketWriter(raw syscall.RawConn, most int) chunkWriter {
	sock := &rawWriter{raw: raw}
	sock.write = sock.writeFD // bound once
	return chunkWriter{try: sock.try, scratch: make([]byte, 0, most*frameBytes+24)}
}

type chunkWriter struct {
	try     func([]byte) (int, error)
	scratch []byte
	pending []byte // Only the suffix of a chunk already partially on the wire.
}

// rawWriter writes without blocking on the hijacked socket. The function
// handed to Control is made once, so that a write allocates nothing.
type rawWriter struct {
	raw   syscall.RawConn
	write func(fd uintptr)
	data  []byte
	n     int
	err   error
}

func (w *rawWriter) writeFD(fd uintptr) {
	for {
		w.n, w.err = syscall.Write(int(fd), w.data)
		if w.err != syscall.EINTR {
			break
		}
	}
}

func (w *rawWriter) try(data []byte) (int, error) {
	w.data = data
	controlErr := w.raw.Control(w.write)
	w.data = nil
	if controlErr != nil {
		return 0, controlErr
	}
	if w.err == syscall.EAGAIN || w.err == syscall.EWOULDBLOCK {
		return 0, nil
	}
	return w.n, w.err
}

func (w *chunkWriter) send(frames []frame) (sent bool, err error) {
	if len(w.pending) != 0 {
		n, err := w.try(w.pending)
		if err != nil {
			return false, err
		}
		w.pending = w.pending[n:]
		if len(w.pending) != 0 {
			return false, nil
		}
	}
	b := strconv.AppendInt(w.scratch[:0], int64(len(frames)*frameBytes), 16)
	b = append(b, '\r', '\n')
	for _, f := range frames {
		b = binary.LittleEndian.AppendUint16(b, uint16(f[0]))
		b = binary.LittleEndian.AppendUint16(b, uint16(f[1]))
	}
	b = append(b, '\r', '\n')
	n, err := w.try(b)
	if err != nil || n == 0 {
		return false, err
	}
	w.pending = b[n:]
	return true, nil
}

func (h *endpoint) stream(done <-chan struct{}, rate int, res *resampler, up *upmix, writer *chunkWriter) {
	h.streamFrom(h.ring.take, done, rate, res, up, writer)
}

// chunkLimit is the most frames a chunk holds: the output of one 5 ms take
// of the source, rounded up, so that a take goes out as one chunk.
func chunkLimit(in, out int) int { return (in/200*out + in - 1) / in }

func (h *endpoint) streamFrom(take func([]frame) (int, uint64), done <-chan struct{}, rate int, res *resampler, up *upmix, writer *chunkWriter) {
	// Output counts stereo pairs, three to a 5.1 frame.
	pairs := up.pairs()
	input := make([]frame, h.rate/200)
	limit := chunkLimit(h.rate, rate)
	scratch := make([]frame, 0, limit)
	wide := make([]frame, 0, limit*pairs)
	// Silence goes through the same filters as sound, so that they and the
	// rear delay ring out into it and carry on from it without a step.
	zeros := make([]frame, len(input))
	step := duration(limit, rate) // while padding, silence goes out a chunk at a time
	clock := newStreamClock(time.Now(), rate)
	h.ring.streamEnd.Store(mono(clock.end()))
	h.ring.driftNS.Store(0)
	defer h.ring.streamEnd.Store(0)
	timer := time.NewTimer(minIdle)
	defer timer.Stop()
	sleep := func(d time.Duration, orSound bool) bool {
		timer.Reset(d)
		var ready chan struct{}
		if orSound {
			ready = h.ring.ready
		}
		select {
		case <-ready:
		case <-timer.C:
		case <-done:
			return false
		}
		return true
	}
	send := func(src []frame) error {
		output := up.process(res.process(src, scratch), wide)
		clock.add(len(output) / pairs)
		for len(output) > 0 {
			count := min(limit*pairs, len(output))
			sent, err := writer.send(output[:count])
			if err != nil {
				return err
			}
			if !sent {
				h.ring.socketDrop(count / pairs)
			}
			output = output[count:]
		}
		h.ring.streamEnd.Store(mono(clock.end().Add(-clock.skew)))
		return nil
	}
	pad := func(n int) error {
		for n > 0 {
			k := min(n, len(zeros))
			before := clock.end()
			if err := send(zeros[:k]); err != nil {
				return err
			}
			h.ring.padding(clock.end().Sub(before))
			n -= k
		}
		return nil
	}
	// armed: the ring has been found empty once, so sound ahead of real
	// time is late sound (a ring full at the start is sent as it is).
	// stalled: this stall has been counted.
	padding, settled, started, armed, stalled := false, false, false, false, false
	var next uint64
	for {
		select {
		case <-done:
			return
		default:
		}
		n, first := take(input)
		if n == 0 {
			settled, armed = false, true
			// Wait for sound until the stream is the wait behind real time,
			// or once padding, one chunk behind.
			behind := time.Duration(h.ring.waitNS.Load())
			if padding {
				behind = step
			}
			if d := time.Until(clock.when(behind)); d > 0 {
				if !sleep(d, true) {
					return
				}
				continue
			}
			// The writer may have been held up since the empty read. Decide
			// whether to pad from the ring as it stands now.
			n, first = take(input)
			if n == 0 {
				if !padding {
					padding = true
					clock.restart()
					if !stalled {
						stalled = true
						h.ring.stall()
					}
				}
				// The whole time missed at once, then a chunk at a time;
				// after a longer hold-up, here or in the middle of this,
				// count again from now.
				for {
					now := time.Now()
					if clock.lead(now) < -catchUpLimit {
						h.ring.skip(-clock.lead(now))
						clock.reset(now)
					}
					if clock.lead(now) > -step {
						break
					}
					if pad(len(zeros)) != nil {
						return
					}
				}
				continue
			}
		}
		// After a long hold-up, count again from the sound in hand instead
		// of sending the missed time.
		skipped := false
		if now := time.Now(); clock.lead(now) < -catchUpLimit {
			inHand := duration(n+h.ring.pending(), h.rate)
			h.ring.skip(max(0, -clock.lead(now)-inHand))
			clock.reset(now.Add(-inHand))
			skipped = true
		}
		// Frames the ring dropped while the writer was held up: silence
		// takes their place, so that the stream stays on real time.
		if started && first != next && !skipped {
			if !stalled {
				stalled = true
				h.ring.stall()
			}
			if pad(int(first-next)) != nil {
				return
			}
		}
		started, next = true, first+uint64(n)
		period := time.Duration(h.ring.periodNS.Load())
		lead := clock.lead(time.Now())
		ahead := lead + duration(n, h.rate)
		late := 0
		// Sound after a wait, or sound that would put the stream more than
		// a period ahead of real time: let a burst land, then drop, oldest
		// first, what would put the stream ahead of where sound continuing
		// the stream should leave it now (clock.due): silence, or the sound
		// before, already took that time.
		if afterWait := padding || lead < -(period+5*time.Millisecond); !settled && (afterWait || armed && ahead > period+lateMargin) {
			settled = true
			if !sleep(settleTime, false) {
				return
			}
			lead = clock.lead(time.Now())
			avail := n + h.ring.pending()
			ahead = lead + duration(avail, h.rate)
			level := clock.onTime(period)
			switch {
			case ahead > period+lateMargin:
				late = min(avail, framesIn(ahead-clock.due(time.Now(), period), h.rate))
			case afterWait && avail <= framesIn(period, h.rate) && ahead < level-period-lateMargin:
				// One period back after a gap shorter than the wait: either
				// a short pause (or sound lost before the daemon), or sound
				// that is only delayed and comes in steps. Hold it until the
				// wait is over: if the rest comes, it all goes out as it is;
				// if not, the gap was real, and silence takes its place in
				// front of the sound held.
				wait := time.Duration(h.ring.waitNS.Load())
				for {
					avail = n + h.ring.pending()
					now := time.Now()
					if ahead = clock.lead(now) + duration(avail, h.rate); ahead >= level-period-lateMargin {
						break // the delayed sound came
					}
					if d := time.Until(clock.when(wait)); d > 0 {
						if !sleep(d, true) {
							return
						}
						continue
					}
					if !stalled {
						stalled = true
						h.ring.stall()
					}
					if pad(framesIn(clock.due(now, period)-ahead, h.rate)) != nil {
						return
					}
					break
				}
			}
		} else if armed && ahead > period+lateMargin {
			late = min(n, framesIn(ahead-clock.due(time.Now(), period), h.rate)) // late sound that landed after the decision
		}
		if late > 0 {
			fromInput := min(late, n)
			n = copy(input, input[fromInput:n])
			dropped := fromInput + h.ring.discard(late-fromInput)
			next += uint64(dropped - fromInput)
			h.ring.lateDrop(duration(dropped, h.rate))
			if n == 0 {
				continue
			}
		}
		if send(input[:n]) != nil {
			return
		}
		padding, stalled = false, false
		now := time.Now()
		clock.mark(now, clock.lead(now), period)
		clock.follow(now, clock.lead(now), period)
		h.ring.driftNS.Store(int64(clock.skew))
	}
}

func listen(address string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if host != "127.0.0.1" {
		return nil, fmt.Errorf("listen host must be 127.0.0.1")
	}
	return net.Listen("tcp4", address)
}
