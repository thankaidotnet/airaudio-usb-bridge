package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// SHA-256 of the fronts of 1700 frames of testSignal after the leading
// silence, recorded from the daemon before the 5.1 layout existed.
var stereoGolden = map[int]string{
	44100: "dc3dcbe91b26c65004b417b90d7c9bab3f61a2441c5745fd5049a10af2f43b68",
	48000: "2f5491aab31cf8cf4fd4e4c3009b10166d5924c2a6ecac537222b999fad7a71d",
}

// A different tone on each side under loud noise, clipped at full scale.
func testSignal(n int) []frame {
	var seed uint32 = 1
	out := make([]frame, n)
	for i := range out {
		var ch [2]int
		for c := range ch {
			seed = seed*1664525 + 1013904223
			noise := int(seed>>16) - 32768
			tone := 20000 * math.Sin(2*math.Pi*float64(i*(997+502*c))/48000)
			ch[c] = int(math.Round(tone)) + noise/2
		}
		out[i] = frame{int16(min(32767, max(-32768, ch[0]))), int16(min(32767, max(-32768, -ch[1])))}
	}
	return out
}

// The front pair of each frame, after any leading frames with silent fronts.
func fronts(payload []byte, frameSize int) []byte {
	for len(payload) >= frameSize && binary.LittleEndian.Uint32(payload) == 0 {
		payload = payload[frameSize:]
	}
	var out []byte
	for i := 0; i+frameSize <= len(payload); i += frameSize {
		out = append(out, payload[i:i+4]...)
	}
	return out
}

// Over HTTP a burst larger than the socket buffers loses whole chunks by
// design, so live checks send 960 frames and compare the first 800 frames of
// sound against the stream loop's output.
func checkLiveFronts(t *testing.T, s *liveServer, resp *http.Response, stereo []byte, frameSize int) {
	t.Helper()
	const sound = 800
	// A period at a time, as a source delivers it: 960 frames at once into
	// a running stream would be sound ahead of real time, which the writer
	// drops.
	go func() {
		signal := testSignal(960)
		for i := 0; i < len(signal); i += 240 {
			s.ring.put(signal[i : i+240])
			time.Sleep(5 * time.Millisecond)
		}
	}()
	got := fronts(readSound(t, resp.Body, frameSize, sound), frameSize)
	if !bytes.Equal(got, fronts(stereo, frameBytes)[:sound*frameBytes]) {
		t.Fatalf("live fronts differ, socket drops %d", s.ring.snapshot().socketDropped)
	}
}

// Run the stream loop on input already waiting in the ring, for a client that
// accepts every chunk, and return the payload made from that input.
func streamPayload(t *testing.T, input []frame, rate int, up *upmix) []byte {
	t.Helper()
	r := newRing(len(input))
	r.put(input)
	h := &endpoint{r, 48000, newFilter(48000, 44100)}
	var f *filter
	if rate != h.rate {
		f = h.to44100
	}
	want := len(input) * rate / h.rate * frameBytes * up.pairs()
	var wire bytes.Buffer
	done := make(chan struct{})
	sent := 0
	w := chunkWriter{scratch: make([]byte, 0, rate/200*frameBytes*up.pairs()+24), try: func(b []byte) (int, error) {
		size, err := strconv.ParseInt(string(b[:bytes.IndexByte(b, '\r')]), 16, 64)
		if err != nil {
			return 0, err
		}
		wire.Write(b)
		if sent < want && sent+int(size) >= want {
			close(done)
		}
		sent += int(size)
		return len(b), nil
	}}
	h.stream(done, rate, f.stream(), up, &w)
	wire.WriteString("0\r\n\r\n")
	payload, err := io.ReadAll(httputil.NewChunkedReader(&wire))
	if err != nil || len(payload) < want {
		t.Fatalf("%d of %d bytes: %v", len(payload), want, err)
	}
	return payload[:want]
}

func (s *liveServer) attach(t *testing.T, query string) *http.Response {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		resp, err := s.client.Get(s.url + query)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode == http.StatusOK {
			t.Cleanup(func() { resp.Body.Close() })
			return resp
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict || time.Now().After(deadline) {
			t.Fatalf("%s: %d", query, resp.StatusCode)
		}
		time.Sleep(time.Millisecond)
	}
}

// Read past any frames with silent fronts, then m frames.
func readSound(t *testing.T, body io.Reader, frameSize, m int) []byte {
	t.Helper()
	r := bufio.NewReader(body)
	buf := make([]byte, frameSize*m)
	for {
		if _, err := io.ReadFull(r, buf[:frameSize]); err != nil {
			t.Fatal(err)
		}
		if binary.LittleEndian.Uint32(buf) != 0 {
			break
		}
	}
	if _, err := io.ReadFull(r, buf[frameSize:]); err != nil {
		t.Fatal(err)
	}
	return buf
}

func checkSurroundHeader(t *testing.T, resp *http.Response, rate int) {
	t.Helper()
	if resp.Header.Get("Content-Type") != "audio/wav" || resp.Header.Get("Cache-Control") != "no-store" ||
		resp.ContentLength != -1 || !slices.Equal(resp.TransferEncoding, []string{"chunked"}) {
		t.Fatal(resp.Header, resp.TransferEncoding, resp.ContentLength)
	}
	var h [68]byte
	if _, err := io.ReadFull(resp.Body, h[:]); err != nil {
		t.Fatal(err)
	}
	if h != surroundHeader(rate) {
		t.Fatalf("unexpected header %x", h)
	}
}

// Stereo output of the stream loop, checked against the recording.
func stereoReference(t *testing.T, rate int) []byte {
	t.Helper()
	payload := streamPayload(t, testSignal(1920), rate, nil)
	sum := sha256.Sum256(fronts(payload, frameBytes)[:1700*frameBytes])
	if got := hex.EncodeToString(sum[:]); got != stereoGolden[rate] {
		t.Fatalf("%d Hz stereo differs from the recording: %s", rate, got)
	}
	return payload
}

func TestStereoUnchanged(t *testing.T) {
	stereo := map[int][]byte{44100: stereoReference(t, 44100), 48000: stereoReference(t, 48000)}
	s := startServer(t, 0)
	for query, rate := range map[string]int{"": 44100, "?layout=stereo": 44100, "?rate=44100&layout=stereo": 44100, "?layout=stereo&rate=48000": 48000} {
		resp := s.attach(t, query)
		checkHeader(t, resp, rate)
		checkLiveFronts(t, s, resp, stereo[rate], frameBytes)
		resp.Body.Close()
	}
}

func TestSurroundHeader(t *testing.T) {
	for rate, fields := range map[int]string{44100: "44ac000030130800", 48000: "80bb000000ca0800"} {
		want, err := hex.DecodeString("52494646ffffffff57415645666d742028000000feff0600" + fields +
			"0c00100016001000" + "3f000000" + "0100000000001000800000aa00389b71" + "64617461ffffffff")
		if err != nil {
			t.Fatal(err)
		}
		got := surroundHeader(rate)
		if !bytes.Equal(got[:], want) {
			t.Fatalf("%d: %x want %x", rate, got, want)
		}
		channels := binary.LittleEndian.Uint16(got[22:])
		byteRate := binary.LittleEndian.Uint32(got[28:])
		blockAlign := binary.LittleEndian.Uint16(got[32:])
		if channels != 6 || blockAlign != 12 || byteRate != uint32(rate)*12 {
			t.Fatal(channels, blockAlign, byteRate)
		}
	}
	// The README's two-second capture: header plus two seconds of frames.
	if h := surroundHeader(44100); len(h)+2*int(binary.LittleEndian.Uint32(h[28:])) != 1058468 {
		t.Fatal("two seconds at 44100 Hz is not 1058468 bytes")
	}
}

func TestSurroundFrontsMatchStereo(t *testing.T) {
	input := testSignal(1920)
	references := map[int][]byte{}
	for _, rate := range []int{44100, 48000} {
		stereo := stereoReference(t, rate)
		references[rate] = stereo
		wide := streamPayload(t, input, rate, newUpmix(rate, surround))
		for i := range len(stereo) / frameBytes {
			fronts, centre := wide[i*12:i*12+4], binary.LittleEndian.Uint16(wide[i*12+4:])
			if !bytes.Equal(fronts, stereo[i*4:i*4+4]) || centre != 0 {
				t.Fatalf("%d Hz frame %d: fronts %x centre %d, stereo %x", rate, i, fronts, centre, stereo[i*4:i*4+4])
			}
		}
		t.Logf("%d Hz: %d frames, fronts equal to stereo from the first frame", rate, len(stereo)/frameBytes)
	}
	s := startServer(t, 0)
	for query, rate := range map[string]int{"?layout=5.1": 44100, "?rate=48000&layout=5.1": 48000} {
		resp := s.attach(t, query)
		checkSurroundHeader(t, resp, rate)
		checkLiveFronts(t, s, resp, references[rate], 12)
		resp.Body.Close()
	}
}

func TestSurroundResetsWithStream(t *testing.T) {
	// Left-only sound, then idle silence, then sound equal on both sides. The
	// rears after the silence must hold nothing from before it.
	const n, m = 960, 240
	before, after := make([]frame, n), make([]frame, n)
	for i := range before {
		v := int16(math.Round(16000 * math.Sin(2*math.Pi*float64(i)*440/48000)))
		w := int16(math.Round(16000 * math.Sin(2*math.Pi*float64(i+1)*440/48000))) // never 0 at the start
		before[i], after[i] = frame{v, 0}, frame{w, w}
	}
	r := newRing(n)
	r.put(before)
	h := &endpoint{r, 48000, nil}
	var payload []byte
	resumed, begun := -1, false
	done := make(chan struct{})
	w := chunkWriter{scratch: make([]byte, 0, 64), try: func(c []byte) (int, error) {
		data := c[bytes.IndexByte(c, '\n')+1 : len(c)-2]
		payload = append(payload, data...)
		if resumed < 0 && len(payload) > n*12 && bytes.Equal(data, make([]byte, len(data))) {
			resumed = len(payload)
			r.put(after[:m]) // one period, as a source resumes; 20 ms at once would be late sound
			return len(c), nil
		}
		// The catch-up silence may go on past the chunk that put the new
		// sound: it begins at its first sound in the fronts.
		for ; resumed >= 0 && !begun && resumed+12 <= len(payload); resumed += 12 {
			if binary.LittleEndian.Uint32(payload[resumed:]) != 0 {
				begun = true
				break
			}
		}
		if begun && len(payload)-len(data) < resumed+m*12 && len(payload) >= resumed+m*12 {
			close(done)
		}
		return len(c), nil
	}}
	h.stream(done, 48000, (*filter)(nil).stream(), newUpmix(48000, surround), &w)
	var rears int
	for i := range m {
		f := payload[resumed+i*12:]
		if int16(binary.LittleEndian.Uint16(f)) != after[i][0] {
			t.Fatalf("frame %d after the silence is not the new sound", i)
		}
		if binary.LittleEndian.Uint32(f[8:]) != 0 {
			rears++
		}
	}
	if rears != 0 {
		t.Fatalf("%d frames after the silence carry old rear sound", rears)
	}
}

func TestSurroundCentreCancels(t *testing.T) {
	const amplitude = 8000.0
	for _, rate := range []int{44100, 48000} {
		in := make([]frame, rate)
		for i := range in {
			phase := 2 * math.Pi * float64(i) / float64(rate)
			v := int16(math.Round(amplitude*math.Sin(50*phase) + amplitude*math.Sin(1000*phase)))
			in[i] = frame{v, v}
		}
		out := newUpmix(rate, surround).process(in, nil)
		var power float64
		for i := range in {
			if out[3*i+2] != (frame{}) {
				t.Fatalf("%d Hz frame %d: rears %v", rate, i, out[3*i+2])
			}
			if i >= rate/2 {
				power += float64(out[3*i+1][1]) * float64(out[3*i+1][1])
			}
		}
		level := 10*math.Log10(power/float64(rate-rate/2)/(amplitude*amplitude/2)) - surround.subDB
		t.Logf("%d Hz: rears silent; sub carries the 50 Hz part at %+.3f dB re the sub level", rate, level)
		if math.Abs(level) > 0.1 {
			t.Fatalf("sub level %.3f dB", level)
		}
	}
}

func TestSurroundRearDelay(t *testing.T) {
	const click = 100
	for _, rate := range []int{44100, 48000} {
		d := rearDelay(rate, surround.rearDelayMS)
		in := make([]frame, click+2*d)
		in[click] = frame{20000, 0}
		out := newUpmix(rate, surround).process(in, nil)
		first := func(pair, ch int) int {
			for i := range in {
				if out[3*i+pair][ch] != 0 {
					return i
				}
			}
			return -1
		}
		front, rearLeft, rearRight := first(0, 0), first(2, 0), first(2, 1)
		peak, sub := 0, 0
		for i := range in {
			if magnitude(out[3*i+2][0]) > magnitude(out[3*peak+2][0]) {
				peak = i
			}
			sub = max(sub, magnitude(out[3*i+1][1]))
		}
		t.Logf("%d Hz: designed delay %d samples (%.3f ms); left-only click at %d reaches FL %d, BR %d, BL %d, BL peak %d (+%d), sub peak %d",
			rate, d, float64(d)*1000/float64(rate), click, front, rearRight, rearLeft, peak, peak-click, sub)
		if front != click || first(0, 1) != -1 || rearRight != click+d || rearLeft != click+d+1 || sub == 0 {
			t.Fatal("wrong delays")
		}
	}
}

// Steady-state levels in dB relative to the input amplitude.
func levels(rate int, hz, left, right float64) (sub, rearLeft, rearRight, rearMono float64) {
	const amplitude = 20000.0
	in := make([]frame, rate)
	for i := range in {
		x := amplitude * math.Sin(2*math.Pi*hz*float64(i)/float64(rate))
		in[i] = frame{int16(math.Round(left * x)), int16(math.Round(right * x))}
	}
	out := newUpmix(rate, surround).process(in, nil)
	var p [4]float64
	for i := rate / 2; i < rate; i++ {
		s, bl, br := float64(out[3*i+1][1]), float64(out[3*i+2][0]), float64(out[3*i+2][1])
		for c, v := range []float64{s, bl, br, (bl + br) / 2} {
			p[c] += v * v
		}
	}
	db := func(power float64) float64 {
		return 10 * math.Log10(power/float64(rate-rate/2)/(amplitude*amplitude/2))
	}
	return db(p[0]), db(p[1]), db(p[2]), db(p[3])
}

func TestSurroundFilters(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		sub := map[float64]float64{}
		for _, hz := range []float64{50, 100, 200, 300, 1000} {
			level, _, _, _ := levels(rate, hz, 1, 1)
			sub[hz] = level - surround.subDB
		}
		t.Logf("%d Hz sub, re its level: 50 Hz %+.2f dB, 200 Hz %+.1f dB, 300 Hz %+.1f dB, 1 kHz %+.1f dB", rate, sub[50], sub[200], sub[300], sub[1000])
		if math.Abs(sub[50]) > 0.1 || math.Abs(sub[100]+3.01) > 0.3 || sub[1000] > -70 {
			t.Fatalf("sub response: 100 Hz %+.2f dB", sub[100])
		}
		rear := map[float64]float64{}
		for _, hz := range []float64{1000, 7000, 14000, 18000} {
			_, bl, _, _ := levels(rate, hz, 1, 0)
			rear[hz] = bl - surround.rearDB
		}
		_, bl, br, mono := levels(rate, 1000, 1, 0)
		t.Logf("%d Hz left-only into BL, re its level: 1 kHz %+.2f dB, 7 kHz %+.1f dB, 14 kHz %+.1f dB, 18 kHz %+.1f dB; at 1 kHz BR-BL %+.2f dB, (BL+BR)/2-BL %+.2f dB",
			rate, rear[1000], rear[7000], rear[14000], rear[18000], br-bl, mono-bl)
		if math.Abs(rear[1000]) > 0.1 || math.Abs(rear[7000]+3.01) > 0.3 || rear[14000] > -15 || rear[18000] > -25 || math.Abs(br-bl) > 0.1 || math.Abs(mono-bl+3.01) > 0.5 {
			t.Fatal("rear response")
		}

		// Independent noise on each side. Plain L-R and R-L rears would
		// correlate at -1 and sum to nothing.
		seed := uint32(7)
		in := make([]frame, rate)
		for i := range in {
			for c := range 2 {
				seed = seed*1664525 + 1013904223
				in[i][c] = int16(int(seed>>16)-32768) / 4
			}
		}
		out := newUpmix(rate, surround).process(in, nil)
		var lr, ll, rr float64
		for i := rate / 2; i < rate; i++ {
			l, r := float64(out[3*i+2][0]), float64(out[3*i+2][1])
			lr, ll, rr = lr+l*r, ll+l*l, rr+r*r
		}
		rho := lr / math.Sqrt(ll*rr)
		t.Logf("%d Hz rear correlation for uncorrelated noise: %+.4f", rate, rho)
		if math.Abs(rho) > 0.05 {
			t.Fatal("rears correlated")
		}
	}
}

// Digital silence after sound must bring every filter to exactly zero. A
// state left to decay on its own stays subnormal forever.
func TestSurroundComesToRest(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		u := newUpmix(rate, surround)
		sound := testSignal(rate / 10)
		u.process(sound, nil)
		silence := make([]frame, rate)
		var out []frame
		for range 3 {
			out = u.process(silence, out)
		}
		if u.split != u.fresh {
			t.Fatalf("%d Hz: filter state after 3 s of digital silence: %+v", rate, u.split)
		}
		for i, f := range out {
			if f != (frame{}) {
				t.Fatalf("%d Hz: pair %d is %v after 2 s of digital silence", rate, i, f)
			}
		}
	}
}

// The default rear level leaves headroom on these opposite square waves at
// three quarters of full scale. Extreme inputs can still reach the hard clamp.
func TestSurroundDefaultHeadroom(t *testing.T) {
	const level = 24576 // 0.75 of full scale
	for _, rate := range []int{44100, 48000} {
		peak := 0
		for _, half := range []int{1, 2, 3, 7, 24, 50, 240, 480, 2400, 4800, 24000} {
			in := make([]frame, 2*rate)
			for i := range in {
				v := int16(level)
				if i/half%2 != 0 {
					v = -level
				}
				in[i] = frame{v, -v}
			}
			out := newUpmix(rate, surround).process(in, nil)
			for i := 2; i < len(out); i += 3 {
				peak = max(peak, magnitude(out[i][0]), magnitude(out[i][1]))
			}
		}
		t.Logf("%d Hz: rear peak %d (%.1f%% of full scale) for opposite squares at 75%%", rate, peak, 100*float64(peak)/32767)
		if peak >= 32767 {
			t.Fatalf("%d Hz: the default rear level clips", rate)
		}
	}
}

// This pins the existing clamp, which already passed before the timing fixes.
// Sample each rear near its overshoot after a full-scale polarity flip.
func TestSurroundPolarityFlipSaturates(t *testing.T) {
	const half = 24000
	in := make([]frame, 2*half+1000)
	for i := range in {
		in[i] = frame{32767, -32768}
		if i/half%2 != 0 {
			in[i] = frame{-32768, 32767}
		}
	}
	for _, rate := range []int{44100, 48000} {
		out := newUpmix(rate, surround).process(in, nil)
		delay := rearDelay(rate, surround.rearDelayMS)
		for flip, want := range []frame{{32767, -32768}, {-32768, 32767}} {
			start := (flip+1)*half + delay
			got := frame{out[3*(start+250)+2][0], out[3*(start+93)+2][1]}
			if got != want {
				t.Errorf("%d Hz flip %d: rear peaks %v, want %v", rate, flip+1, got, want)
			}
		}
	}
}

func TestSurroundNeverWraps(t *testing.T) {
	const scale = 64
	full := func(high bool) int16 {
		if high {
			return 32767
		}
		return -32768
	}
	seed := uint32(3)
	patterns := map[string]func(i int) frame{
		"opposite dc":         func(i int) frame { return frame{full(i/4800%2 == 0), full(i/4800%2 != 0)} },
		"opposite square 6":   func(i int) frame { return frame{full(i/3%2 == 0), full(i/3%2 != 0)} },
		"opposite square 100": func(i int) frame { return frame{full(i/50%2 == 0), full(i/50%2 != 0)} },
		"same square 960":     func(i int) frame { return frame{full(i/480%2 == 0), full(i/480%2 == 0)} },
		"random": func(int) frame {
			seed = seed*1664525 + 1013904223
			return frame{full(seed&1<<20 != 0), full(seed&1<<21 != 0)}
		},
	}
	quiet := 20 * math.Log10(scale)
	for _, rate := range []int{44100, 48000} {
		for _, loud := range []surroundTuning{surround, {rearDB: 0, subDB: 0, rearDelayMS: surround.rearDelayMS}} {
			reference := surroundTuning{loud.rearDB - quiet, loud.subDB - quiet, loud.rearDelayMS}
			rails := map[string]int{}
			for name, pattern := range patterns {
				in := make([]frame, rate)
				for i := range in {
					in[i] = pattern(i)
				}
				got := newUpmix(rate, loud).process(in, nil)
				ref := newUpmix(rate, reference).process(in, nil)
				for i := range got {
					if i%3 == 0 {
						continue // fronts
					}
					for ch := range 2 {
						want := min(32767, max(-32768, scale*int(ref[i][ch])))
						if v := int(got[i][ch]); max(v-want, want-v) > scale/2+1 {
							t.Fatalf("%d Hz %+v %s pair %d ch %d: %d, unsaturated %d", rate, loud, name, i, ch, v, scale*int(ref[i][ch]))
						} else if v == 32767 || v == -32768 {
							rails[name]++
						}
					}
				}
			}
			t.Logf("%d Hz rear %+g dB sub %+g dB: saturated samples %v", rate, loud.rearDB, loud.subDB, rails)
			if rails["opposite dc"] == 0 {
				t.Fatal("worst case did not reach full scale")
			}
		}
	}
}

func TestSurroundIdleSilence(t *testing.T) {
	s := startServer(t, 0)
	for query, rate := range map[string]int{"?rate=48000&layout=5.1": 48000, "?layout=5.1": 44100} {
		resp := s.attach(t, query)
		checkSurroundHeader(t, resp, rate)
		buf := make([]byte, rate/10*12)
		start := time.Now()
		if _, err := io.ReadFull(resp.Body, buf); err != nil || !bytes.Equal(buf, make([]byte, len(buf))) {
			t.Fatalf("idle source: %v", err)
		}
		d := time.Since(start)
		t.Logf("%q: 100 ms of six-channel silence in %v", query, d.Round(time.Millisecond))
		if d < 90*time.Millisecond || d > time.Second {
			t.Fatalf("100ms of silence took %v", d)
		}
		resp.Body.Close()
	}
}

// Every chunk holds whole frames and at most one 5 ms take's output, in both
// layouts. Silence for an idle source comes a take at a time.
func TestSurroundChunks(t *testing.T) {
	c := defaults()
	c.kind = "tone"
	for _, tc := range []struct {
		query string
		rate  int
		idle  bool
		size  int
	}{
		{"?layout=5.1", 44100, true, 12}, {"?rate=48000&layout=5.1", 48000, true, 12},
		{"?layout=5.1", 44100, false, 12}, {"?rate=48000&layout=5.1", 48000, false, 12},
		{"", 44100, true, 4}, {"?rate=48000", 48000, true, 4},
		{"?layout=stereo", 44100, false, 4}, {"?rate=48000&layout=stereo", 48000, false, 4},
	} {
		query, rate, size := tc.query, tc.rate, tc.size
		s := startServer(t, 0)
		if !tc.idle {
			go capture(t.Context(), s.ring, c.open, false, 0)
		}
		u, err := url.Parse(s.url)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.Dial("tcp4", u.Host)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "GET %s%s HTTP/1.1\r\nHost: bridge\r\n\r\n", u.Path, query)
		r := bufio.NewReader(conn)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if line == "\r\n" {
				break
			}
		}
		chunk := func() []byte {
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			size, err := strconv.ParseInt(strings.TrimSpace(line), 16, 64)
			if err != nil {
				t.Fatal(err)
			}
			b := make([]byte, size+2)
			if _, err := io.ReadFull(r, b); err != nil || string(b[size:]) != "\r\n" {
				t.Fatal("bad chunk", err)
			}
			return b[:size]
		}
		wide, narrow := surroundHeader(rate), wavHeader(rate)
		header := wide[:]
		if size == 4 {
			header = narrow[:]
		}
		if !bytes.Equal(chunk(), header) {
			t.Fatal("header chunk")
		}
		frames, loud := 0, false
		chunks := 200 // the tone pauses for 250 ms at a time
		if tc.idle {
			chunks = 40
		}
		for range chunks {
			b := chunk()
			// A chunk is the output of one 5 ms take: 220 or 221 frames at
			// 44.1 kHz, so that a 221-frame take is not split into 220 and 1.
			most := chunkLimit(48000, rate)
			if len(b) == 0 || len(b)%size != 0 || len(b) > most*size || tc.idle && len(b) != most*size && len(b) != rate/200*size {
				t.Fatalf("%q idle=%t: chunk of %d bytes", query, tc.idle, len(b))
			}
			frames += len(b) / size
			loud = loud || !bytes.Equal(b, make([]byte, len(b)))
		}
		t.Logf("%q idle=%t: %d chunks of whole %d-byte frames, at most %d frames each, %d frames", query, tc.idle, chunks, size, chunkLimit(48000, rate), frames)
		if loud == tc.idle {
			t.Fatal("tone", loud)
		}
		s.request(t, "GET", query, http.StatusConflict).Body.Close()
	}
}

func TestSurroundLayoutRefused(t *testing.T) {
	s := startServer(t, 0)
	for q, want := range map[string]string{
		"?layout=7.1": "unsupported layout\n", "?layout=": "unsupported layout\n",
		"?layout=5.1&layout=stereo": "unsupported layout\n", "?layout=STEREO": "unsupported layout\n",
		"?rate=48000&layout=mono": "unsupported layout\n", "?layout=5.1&rate=22050": "unsupported rate\n",
	} {
		resp := s.request(t, "GET", q, http.StatusNotAcceptable)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != want {
			t.Fatalf("%s: %q", q, body)
		}
	}
}

func TestSurroundSocketDropsCountFrames(t *testing.T) {
	for _, up := range []*upmix{nil, newUpmix(48000, surround)} {
		r := newRing(1920)
		r.put(testSignal(1920))
		h := &endpoint{r, 48000, nil}
		done := make(chan struct{})
		offered := 0
		w := chunkWriter{scratch: make([]byte, 0, 64), try: func(b []byte) (int, error) {
			size, err := strconv.ParseInt(string(b[:bytes.IndexByte(b, '\r')]), 16, 64)
			if err != nil {
				return 0, err
			}
			want := 1920 * frameBytes * up.pairs()
			if offered < want && offered+int(size) >= want {
				close(done)
			}
			offered += int(size)
			return 0, nil // the socket never accepts a byte
		}}
		h.stream(done, 48000, (*filter)(nil).stream(), up, &w)
		if got := r.snapshot().socketDropped; got != 1920 {
			t.Fatalf("%d pairs per frame: %d frames dropped, want 1920", up.pairs(), got)
		}
	}
}

func TestSurroundFlags(t *testing.T) {
	c := defaults()
	if c.surround != surround || c.validate() != nil {
		t.Fatal(c.surround, c.validate())
	}
	if surround != (surroundTuning{rearDB: -12, subDB: -6, rearDelayMS: 12}) || rearCornerHz != 7000 || subCornerHz != 100 || rearCancel != 1 {
		t.Fatal("the defaults changed: update the README and the headroom reasoning with them", surround)
	}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	c.flags(fs)
	if err := fs.Parse([]string{"-rear-db", "-3.5", "-rear-delay-ms", "15", "-sub-db", "-10"}); err != nil {
		t.Fatal(err)
	}
	if c.surround != (surroundTuning{rearDB: -3.5, subDB: -10, rearDelayMS: 15}) || c.validate() != nil {
		t.Fatal(c.surround)
	}
	for name, change := range map[string]func(*surroundTuning){
		"rear-db above 0":        func(s *surroundTuning) { s.rearDB = 0.5 },
		"rear-db NaN":            func(s *surroundTuning) { s.rearDB = math.NaN() },
		"sub-db below -40":       func(s *surroundTuning) { s.subDB = -41 },
		"sub-db NaN":             func(s *surroundTuning) { s.subDB = math.NaN() },
		"rear-delay-ms above 50": func(s *surroundTuning) { s.rearDelayMS = 51 },
		"rear-delay-ms negative": func(s *surroundTuning) { s.rearDelayMS = -1 },
	} {
		c := defaults()
		change(&c.surround)
		if c.validate() == nil {
			t.Fatal("accepted", name)
		}
	}
}

func BenchmarkSurround(b *testing.B) {
	u := newUpmix(44100, surround)
	in := testSignal(220)
	out := make([]frame, 0, 3*len(in))
	for b.Loop() {
		u.process(in, out)
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(in)), "ns/frame")
}

func BenchmarkResampler(b *testing.B) {
	r := newFilter(48000, 44100).stream()
	in := testSignal(240)
	out := make([]frame, 0, 221)
	for b.Loop() {
		r.process(in, out)
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*220), "ns/frame")
}
