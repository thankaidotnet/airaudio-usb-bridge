package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func keys(m map[string]any) []string { return slices.Sorted(maps.Keys(m)) }

func TestStatusFields(t *testing.T) {
	p := newFakePhone(t, "uac2")
	g := p.manager("auto", "auto")
	g.setup()
	untilApplied(t, g, time.Now())
	r := newRing(1920)
	r.info.Store(&sourceInfo{sourceLabel{"gadget", "UAC2Gadget"}, format{rate: 48000, period: 240}})
	r.setSource(capturing)
	r.meter.add(make([]frame, 48000), 48000)
	s := &statusSource{started: time.Now().Add(-90 * time.Second), ring: r, gadget: g, usb: &usbObserver{env: p.env}, pick: newCardPicker(), rate: 48000, pcmURL: "http://127.0.0.1:47000/v1/pcm?rate=44100"}
	s.usb.refresh(time.Now())
	b, err := json.Marshal(s.report(time.Now()))
	must(t, err)
	var got map[string]any
	must(t, json.Unmarshal(b, &got))
	want := map[string][]string{
		"":             {"audio", "capabilities", "client", "counters", "gadget", "input", "messages", "monitor", "source", "stream", "uptime_s", "version"},
		"input":        {"gaps", "gaps_last_minute", "last_gap_age_s", "last_gap_ms", "lost_ms", "max_late_ms_last_minute"},
		"stream":       {"drift_ms", "late_dropped_ms", "late_drops", "offset_ms", "padded_ms", "padded_stalls", "skipped_ms", "wait_ms"},
		"gadget":       {"active", "adb", "applied", "controller", "controller_state", "failures", "functions", "host_connected", "reapplies", "requested"},
		"source":       {"buffer_ms", "card", "kind", "period", "periods", "queue_ms", "rate", "state"},
		"audio":        {"peak_dbfs", "present"},
		"client":       {"attached", "takeovers"},
		"counters":     {"frames_dropped", "frames_in", "frames_out", "overruns", "socket_frames_dropped"},
		"capabilities": {"uac1spk", "uac2"},
		"monitor": {"available", "coarse_corrections", "cushion_raises", "delay_ms", "dropped_ms", "fine_corrections", "last_error", "latency_ms", "level_ms",
			"low_point_ms", "padded_ms", "path", "player_dropped_ms", "restarts", "state", "step_ms", "target_ms", "underruns", "wanted"},
	}
	for section, fields := range want {
		m := got
		if section != "" {
			m = got[section].(map[string]any)
		}
		if !slices.Equal(keys(m), fields) {
			t.Errorf("%q fields %v, want %v", section, keys(m), fields)
		}
	}
	if !strings.Contains(string(b), `"version":"`+version+`","uptime_s":90,"gadget":{"requested":"auto","active":"uac2","adb":true,"functions":["ffs.adb","uac2.pcm"],"controller":"a600000.dwc3","controller_state":"configured","host_connected":true,"applied":"uac2","reapplies":0,"failures":0},"source":{"state":"capturing","kind":"gadget","card":"UAC2Gadget","rate":48000,"period":240,"periods":0,"buffer_ms":0,"queue_ms":0},"audio":{"present":false,"peak_dbfs":[-96,-96]},"client":{"attached":false,"takeovers":0},"input":{"gaps":0,"lost_ms":0,"last_gap_ms":0,"last_gap_age_s":null,"gaps_last_minute":0,"max_late_ms_last_minute":0},"stream":{"offset_ms":null,"padded_ms":0,"padded_stalls":0,"late_dropped_ms":0,"late_drops":0,"wait_ms":20,"skipped_ms":0,"drift_ms":null}`) ||
		!strings.Contains(string(b), `"capabilities":{"uac1spk":false,"uac2":true}`) {
		t.Fatalf("%s", b)
	}
	var codes []string
	for _, m := range s.report(time.Now()).Messages {
		codes = append(codes, m.Code)
	}
	if !slices.Equal(codes, []string{"no_console_speaker", "adb_on", "no_sound"}) {
		t.Fatal(codes)
	}

	// Off: nothing about USB setup, capabilities unknown, an empty list rather than null.
	r = newRing(1920)
	s = &statusSource{started: time.Now(), ring: r, usb: &usbObserver{env: gadgetEnv{udcDir: t.TempDir(), fs: osFS{}}}, rate: 48000}
	b, err = json.Marshal(s.report(time.Now()))
	must(t, err)
	if !strings.Contains(string(b), `"gadget":{"requested":"off","active":"none","adb":false,"functions":[],"controller":"","controller_state":"","host_connected":false,"applied":"none","reapplies":0,"failures":0},"source":{"state":"absent","kind":"","card":"","rate":0,"period":0,"periods":0,"buffer_ms":0,"queue_ms":0},"audio":{"present":false,"peak_dbfs":null}`) ||
		!strings.Contains(string(b), `"capabilities":{"uac1spk":null,"uac2":null},"monitor":{"wanted":false,`) ||
		!strings.Contains(string(b), `"messages":[{"code":"no_source","text":"Waiting for a sound card to read from."}]}`) {
		t.Fatalf("%s", b)
	}
}

func TestStatusMessages(t *testing.T) {
	yes, no := true, false
	s := &statusSource{pick: newCardPicker(), rate: 48000, pcmURL: "http://127.0.0.1:47000/v1/pcm?rate=44100"}
	usb := gadgetReport{Requested: "auto", Active: "uac1spk"}
	capturingFrom := func(kind string) sourceReport { return sourceReport{State: "capturing", Kind: kind} }
	for _, tc := range []struct {
		r    statusReport
		g    gadgetState
		want []string
	}{
		{statusReport{Gadget: usb, Source: capturingFrom("gadget")}, gadgetState{requested: "auto", uac1spk: &yes, uac2: &yes}, []string{"no_host"}},
		{statusReport{Gadget: gadgetReport{Active: "uac1spk", HostConnected: true}, Source: capturingFrom("gadget"), Audio: audioReport{Present: true}, Client: clientReport{Attached: true}}, gadgetState{uac1spk: &yes}, []string{}},
		{statusReport{Gadget: gadgetReport{Active: "uac1spk", HostConnected: true}, Source: capturingFrom("gadget"), Audio: audioReport{Present: true}}, gadgetState{uac1spk: &yes}, []string{"no_reader"}},
		{statusReport{Gadget: gadgetReport{Active: "none"}, Source: sourceReport{State: "absent"}}, gadgetState{requested: "auto", problem: errNoFunction, uac1spk: &no, uac2: &no}, []string{"no_usb_speaker"}},
		{statusReport{Gadget: gadgetReport{Active: "none"}, Source: sourceReport{State: "absent"}}, gadgetState{problem: errNotRoot}, []string{"not_root"}},
		{statusReport{Gadget: gadgetReport{Active: "none"}, Source: sourceReport{State: "absent"}}, gadgetState{problem: errNoGadget}, []string{"no_usb_settings"}},
		{statusReport{Gadget: gadgetReport{Active: "none"}, Source: sourceReport{State: "absent"}}, gadgetState{problem: os.ErrDeadlineExceeded, uac2: &yes}, []string{"usb_setup_failed"}},
		// Android has file transfer set: the bridge stands back and says how to get the speaker back.
		{statusReport{Gadget: gadgetReport{Active: "none", HostConnected: true}, Source: sourceReport{State: "absent"}}, gadgetState{function: "uac1spk", other: "mtp.gs0", uac1spk: &yes}, []string{"usb_mode_other"}},
		{statusReport{Gadget: gadgetReport{Active: "none"}, Source: sourceReport{State: "absent"}}, gadgetState{function: "uac2", other: "rndis.rndis", uac1spk: &no}, []string{"usb_mode_other"}},
		{statusReport{Gadget: gadgetReport{Active: "none"}, Source: sourceReport{State: "absent"}}, gadgetState{function: "uac1spk", problem: errStuck}, []string{"usb_stuck"}},
		// An adapter in use: nothing about the USB port.
		{statusReport{Gadget: gadgetReport{Active: "uac2", ADB: true}, Source: capturingFrom("adapter"), Audio: audioReport{Present: true}, Client: clientReport{Attached: true}}, gadgetState{uac1spk: &no}, []string{}},
	} {
		var codes []string
		for _, m := range s.messages(tc.r, &tc.g, false) {
			codes = append(codes, m.Code)
		}
		if !slices.Equal(codes, tc.want) && !(len(codes) == 0 && len(tc.want) == 0) {
			t.Errorf("%+v: %v want %v", tc.r, codes, tc.want)
		}
	}
	if m := s.messages(statusReport{Gadget: gadgetReport{Active: "none"}}, nil, true); len(m) != 2 || m[0].Code != "usb_stuck" {
		t.Fatal("stuck from the observer:", m)
	}
	m := s.messages(statusReport{Gadget: gadgetReport{Active: "none"}, Source: sourceReport{State: "absent"}}, &gadgetState{other: "mtp.gs0"}, false)
	if len(m) != 1 || m[0].Text != "USB is set to file transfer on the phone, so the speaker is off. Switch USB back to No data transfer to use it." {
		t.Fatal(m)
	}
	for function, want := range map[string]string{"mtp.gs0": "file transfer", "ffs.mtp": "file transfer", "ptp.gs1": "PTP", "rndis.rndis": "USB tethering",
		"gsi.rndis": "USB tethering", "ncm.0": "USB tethering", "midi.gs5": "MIDI", "accessory.gs2": "another USB mode", "diag.diag": "another USB mode"} {
		if got := modeName(function); got != want {
			t.Errorf("%s: %q want %q", function, got, want)
		}
	}
	if m := s.messages(statusReport{Source: capturingFrom("test"), Audio: audioReport{Present: true}}, nil, false); len(m) != 1 || !strings.HasSuffix(m[0].Text, "http://127.0.0.1:47000/v1/pcm?rate=44100") {
		t.Fatal(m)
	}
}

func TestMeter(t *testing.T) {
	var m meter
	quiet := make([]frame, 240)
	loud := slices.Repeat([]frame{{-16384, 9}}, 240)
	now := time.Now()
	if _, ok := m.peaks(now); ok {
		t.Fatal("peaks before any audio")
	}
	for range 199 {
		m.add(quiet, 48000)
	}
	m.add(loud, 48000)
	p, ok := m.peaks(time.Now())
	if !ok || p != [2]int{16384, 9} || dbfs(p[0]) != -6 || dbfs(p[1]) != -71.2 || dbfs(32768) != 0 || dbfs(0) != -96 {
		t.Fatal(p, ok, dbfs(p[0]), dbfs(p[1]))
	}
	if _, ok := m.peaks(time.Now().Add(3 * time.Second)); ok {
		t.Fatal("stale peaks reported")
	}
	if n := testing.AllocsPerRun(100, func() { m.add(loud, 48000) }); n != 0 {
		t.Fatalf("%v allocations per period", n)
	}
}

// Status requests while AirAudio reads: never 409, never a gap in the audio.
func TestStatusDuringStream(t *testing.T) {
	l, err := listen("127.0.0.1:0")
	must(t, err)
	r := newRing(9600)
	r.waitNS.Store(int64(500 * time.Millisecond))
	st := &statusSource{started: time.Now(), ring: r, usb: &usbObserver{env: gadgetEnv{udcDir: t.TempDir(), fs: osFS{}}}, pick: newCardPicker(), rate: 48000}
	srv := &http.Server{Handler: &site{&endpoint{r, 48000, newFilter(48000, 44100)}, st, nil, nil, nil, nil, nil}}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	base := "http://" + l.Addr().String()
	client := &http.Client{Timeout: 5 * time.Second}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		buf := make([]frame, 240)
		var n int16
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				for i := range buf {
					n++
					buf[i] = frame{n, -n}
				}
				r.put(buf)
			}
		}
	}()

	resp, err := client.Get(base + "/v1/pcm?rate=48000")
	must(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal(resp.Status)
	}
	checkHeader(t, resp, 48000)

	var wg sync.WaitGroup
	errs := make(chan string, 100)
	wg.Go(func() {
		for range 40 {
			for _, path := range []string{"/v1/status", "/"} {
				res, err := client.Get(base + path)
				if err != nil {
					errs <- err.Error()
					return
				}
				body, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if res.StatusCode != 200 {
					errs <- path + ": " + res.Status
				}
				if path == "/v1/status" && !bytes.Contains(body, []byte(`"client":{"attached":true,"takeovers":0}`)) {
					errs <- "status does not show the client: " + string(body)
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	var prev int16
	var b [frameBytes]byte
	for i := range 24000 {
		if _, err := io.ReadFull(resp.Body, b[:]); err != nil {
			t.Fatal(err)
		}
		left, right := int16(binary.LittleEndian.Uint16(b[:])), int16(binary.LittleEndian.Uint16(b[2:]))
		if left != -right || i > 0 && left != prev+1 {
			t.Fatalf("frame %d: %d %d after %d", i, left, right, prev)
		}
		prev = left
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	// The status requests neither released the slot nor ended the stream,
	// and the one-client rule still holds for a second reader.
	if r.snapshot().client != attached {
		t.Fatal("a status request released the client slot")
	}
	res, err := client.Get(base + "/v1/pcm")
	must(t, err)
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Fatal(res.Status)
	}
	for i := range 4800 {
		if _, err := io.ReadFull(resp.Body, b[:]); err != nil {
			t.Fatal(err)
		}
		if left := int16(binary.LittleEndian.Uint16(b[:])); left != prev+1 {
			t.Fatalf("frame %d after the status requests: %d after %d", i, left, prev)
		}
		prev++
	}
}

func TestStatusPage(t *testing.T) {
	l, err := listen("127.0.0.1:0")
	must(t, err)
	r := newRing(1920)
	srv := &http.Server{Handler: &site{&endpoint{r, 48000, nil}, &statusSource{started: time.Now(), ring: r, usb: &usbObserver{env: gadgetEnv{udcDir: t.TempDir(), fs: osFS{}}}, rate: 48000}, nil, nil, nil, nil, nil}}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	base := "http://" + l.Addr().String()
	res, err := http.Get(base + "/")
	must(t, err)
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/html; charset=utf-8" || !bytes.Equal(page, statusPage) ||
		res.Header.Get("Content-Security-Policy") != "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'" ||
		res.Header.Get("X-Frame-Options") != "DENY" ||
		res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(res.Status, res.Header)
	}
	// The page loads nothing from anywhere. Its one link opens AirAudio through
	// the app's own scheme, and it shows this server's own address as text.
	local := page
	for _, allowed := range []string{
		`href="pcmhttps://connect?v=1&amp;scheme=http&amp;port=47000"`,
		`href="pcmhttps://connect?v=1&amp;scheme=http&amp;port=47000&amp;rate=48000"`,
		`"pcmhttps://connect?v=1&scheme=http&port="`,
		`http://127.0.0.1:47000/v1/pcm?rate=44100`,
		`"http://127.0.0.1:"`,
	} {
		local = bytes.Replace(local, []byte(allowed), nil, 1)
	}
	for _, external := range []string{"http:", "https:", "src=", "href=", "@import", "url("} {
		if bytes.Contains(local, []byte(external)) {
			t.Errorf("page refers to %q", external)
		}
	}
	for _, phrase := range []string{"Console or computer connected", "Sound is arriving", "AirAudio is reading", "prefers-color-scheme:dark", `fetch("/v1/status"`} {
		if !bytes.Contains(page, []byte(phrase)) {
			t.Errorf("page lacks %q", phrase)
		}
	}
	for _, path := range []string{"/", "/v1/status"} {
		for method, want := range map[string]int{"HEAD": 200, "POST": 405, "PUT": 405, "DELETE": 405} {
			req, _ := http.NewRequest(method, base+path, nil)
			res, err := http.DefaultClient.Do(req)
			must(t, err)
			res.Body.Close()
			if res.StatusCode != want {
				t.Errorf("%s %s: %d", method, path, res.StatusCode)
			}
		}
	}
	// Status requests never take the stream's client slot.
	if r.snapshot().client != detached {
		t.Fatal("a status request attached")
	}
	res, err = http.Get(base + "/v1/pcm?rate=48000")
	must(t, err)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal("slot not free after status requests:", res.Status)
	}
	res, err = http.Get(base + "/v1/other")
	must(t, err)
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatal(res.Status)
	}
}

// Only requests addressed to this server by name get the status, so a web
// page that rebinds its own name to 127.0.0.1 cannot read it.
func TestStatusHostCheck(t *testing.T) {
	l, err := listen("127.0.0.1:0")
	must(t, err)
	r := newRing(1920)
	srv := &http.Server{Handler: &site{&endpoint{r, 48000, nil}, &statusSource{started: time.Now(), ring: r, usb: &usbObserver{env: gadgetEnv{udcDir: t.TempDir(), fs: osFS{}}}, rate: 48000}, nil, nil, nil, nil, nil}}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	_, port, _ := net.SplitHostPort(l.Addr().String())
	base := "http://" + l.Addr().String()
	for host, want := range map[string]int{
		"127.0.0.1:" + port: 200, "127.0.0.1": 200, "localhost:" + port: 200, "localhost": 200, "LocalHost:" + port: 200,
		"evil.example:" + port: 403, "evil.example": 403, "127.0.0.1:1": 403, "localhost:1": 403, "127.0.0.2:" + port: 403,
		"localhost.:" + port: 403, "[::1]:" + port: 403, "127.0.0.1.evil.example": 403,
	} {
		for _, path := range []string{"/", "/v1/status"} {
			for _, method := range []string{"GET", "HEAD"} {
				req, _ := http.NewRequest(method, base+path, nil)
				req.Host = host
				res, err := http.DefaultClient.Do(req)
				must(t, err)
				res.Body.Close()
				if res.StatusCode != want {
					t.Errorf("%s %s Host %q: %d want %d", method, path, host, res.StatusCode, want)
				}
			}
		}
	}
	// /v1/pcm too, before anything else: a foreign Host gets 403 for any
	// method and query, and never takes the client slot.
	for _, target := range []string{"HEAD /v1/pcm", "GET /v1/pcm", "GET /v1/pcm?rate=48000", "GET /v1/pcm?rate=1", "POST /v1/pcm", "GET /other"} {
		method, path, _ := strings.Cut(target, " ")
		req, _ := http.NewRequest(method, base+path, nil)
		req.Host = "evil.example:" + port
		res, err := http.DefaultClient.Do(req)
		must(t, err)
		res.Body.Close()
		if res.StatusCode != 403 {
			t.Errorf("%s with a foreign Host: %s", target, res.Status)
		}
	}
	if r.snapshot().client != detached {
		t.Fatal("a refused request took the client slot")
	}
	req, _ := http.NewRequest("HEAD", base+"/v1/pcm", nil)
	req.Host = "localhost"
	res, err := http.DefaultClient.Do(req)
	must(t, err)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal("HEAD /v1/pcm from localhost:", res.Status)
	}
}

func TestStatusRateLimit(t *testing.T) {
	l := newRateLimit(20)
	now := time.Now()
	allowed := 0
	for range 30 {
		if l.allow(now) {
			allowed++
		}
	}
	if allowed != 20 || !l.allow(now.Add(50*time.Millisecond)) || l.allow(now.Add(50*time.Millisecond)) || !l.allow(now.Add(time.Second)) {
		t.Fatalf("%d of 30 at once", allowed)
	}
	var unlimited *rateLimit
	if !unlimited.allow(now) {
		t.Fatal("no limit refused")
	}
	// Through the server: 429 with Retry-After, and the audio path untouched.
	l2, err := listen("127.0.0.1:0")
	must(t, err)
	r := newRing(1920)
	srv := &http.Server{Handler: &site{&endpoint{r, 48000, nil}, &statusSource{started: time.Now(), ring: r, rate: 48000}, newRateLimit(5), nil, nil, nil, nil}}
	go srv.Serve(l2)
	t.Cleanup(func() { srv.Close() })
	base := "http://" + l2.Addr().String()
	codes := map[int]int{}
	for range 10 {
		res, err := http.Get(base + "/v1/status")
		must(t, err)
		res.Body.Close()
		codes[res.StatusCode]++
		if res.StatusCode == 429 && res.Header.Get("Retry-After") != "1" {
			t.Fatal("no Retry-After")
		}
	}
	if codes[200] != 5 || codes[429] != 5 {
		t.Fatalf("codes %v", codes)
	}
	res, err := http.Head(base + "/v1/pcm")
	must(t, err)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal("the audio path was limited:", res.Status)
	}
}

func TestKernelModuleMarkerMessage(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "kmod-loading")
	s := &statusSource{started: time.Now(), ring: newRing(1920), rate: 48000, marker: marker}
	has := func() bool {
		return slices.ContainsFunc(s.report(time.Now()).Messages, func(m message) bool { return m.Code == "kmod_skipped" })
	}
	if has() {
		t.Fatal("reported without a marker")
	}
	must(t, os.WriteFile(marker, []byte("4.14.284-VantomKernel\n"), 0o644))
	if has() {
		t.Fatal("looked at the marker on the request path")
	}
	s.checkMarker()
	if !has() {
		t.Fatal("marker not reported")
	}
	s.marker = ""
	s.checkMarker()
	if has() {
		t.Fatal("reported without -kmod-marker")
	}
}

// AirAudio opens only from a real link with its pcmhttps scheme. The form is
// the one its parser accepts for a plain HTTP source on this phone: version 1,
// scheme http, the port, with host and path left to their defaults
// (127.0.0.1 and /v1/pcm). See HttpsAudioSourceConfig.parsePcmHttpsUri in the
// app.
// A 429 from the request limit keeps the last view: it is not "not answering".
func TestStatusPageKeepsViewOn429(t *testing.T) {
	page := string(statusPage)
	if !strings.Contains(page, "if (r.status !== 429) {\n      const s = await r.json();") {
		t.Fatal("the page does not skip a 429")
	}
}

// The page asks before it applies, says the stream stops, and sends JSON
// with the token from its read.
func TestStatusPageSettings(t *testing.T) {
	page := string(statusPage)
	apply := page[strings.Index(page, `$("apply").onclick`):]
	if !strings.Contains(apply, "if (!confirm(") || strings.Index(apply, "confirm(") > strings.Index(apply, `method: "POST"`) ||
		!strings.Contains(apply, `"Content-Type": "application/json"`) || !strings.Contains(apply, "token: settings.token") ||
		!strings.Contains(page, "AirAudio's stream stops") || !strings.Contains(page, "The bridge is restarting") {
		t.Fatal("the page applies settings without asking, without saying the stream stops, or without JSON and the token")
	}
}

func TestStatusPageLinksToAirAudio(t *testing.T) {
	page := string(statusPage)
	for _, want := range []string{
		`<a class="btn main" id="open" href="pcmhttps://connect?v=1&amp;scheme=http&amp;port=47000">Open in AirAudio</a>`,
		`<a class="btn" id="open48" href="pcmhttps://connect?v=1&amp;scheme=http&amp;port=47000&amp;rate=48000">Open in AirAudio at 48 kHz</a>`,
		`const link = "pcmhttps://connect?v=1&scheme=http&port=" + port;`,
		`$("open").href = link;`,
		`$("open48").href = link + "&rate=48000";`,
		"Needs AirAudio 3.2 or newer. With AirAudio 3.1 use the first button.",
		`"http://127.0.0.1:" + port + "/v1/pcm?rate=44100"`,
		`$("connect").hidden = s.client.attached;`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("status page lacks %q", want)
		}
	}
}

// A forced restart of the phone lost every log line that was not yet on
// disk. Writes are flushed soon after, at most once a second, and not by the
// writer.
func TestLogFileFlushesToDisk(t *testing.T) {
	f, err := openLogFile(filepath.Join(t.TempDir(), "pcm-bridge.log"), 1<<20, false)
	must(t, err)
	var flushes atomic.Int32
	writer := make(chan struct{})
	f.mu.Lock()
	f.sync = func(*os.File) error {
		select {
		case <-writer:
		case <-time.After(5 * time.Second):
			t.Error("the flush ran before the write returned: it is on the writer's path")
		}
		flushes.Add(1)
		return nil
	}
	f.mu.Unlock()
	for range 50 {
		if _, err := f.Write([]byte("a burst of lines\n")); err != nil {
			t.Fatal(err)
		}
	}
	close(writer)
	deadline := time.Now().Add(900 * time.Millisecond)
	for flushes.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := flushes.Load(); n != 1 {
		t.Fatalf("%d flushes within a second of a burst of 50 writes, want 1", n)
	}
	must(t, f.Close())
	must(t, f.Close())
	if _, err := f.Write([]byte("late\n")); err == nil {
		t.Fatal("a write after Close succeeded")
	}
}

func TestLogFileRotates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pcm-bridge.log")
	must(t, os.WriteFile(path, []byte("old line from the last run\n"), 0o644))
	f, err := openLogFile(path, 100, false)
	must(t, err)
	var lines []string
	for i := range 20 {
		line := strings.Repeat(string(rune('a'+i)), 29) + "\n"
		lines = append(lines, line)
		if _, err := f.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	must(t, f.Close())
	current, err := os.ReadFile(path)
	must(t, err)
	previous, err := os.ReadFile(path + ".1")
	must(t, err)
	if len(current) > 100 || len(previous) > 100 {
		t.Fatalf("sizes %d and %d over the cap", len(current), len(previous))
	}
	tail := strings.Join(lines[len(lines)-(len(previous)+len(current))/30:], "")
	if string(previous)+string(current) != tail {
		t.Fatalf("lost or reordered lines:\n%s---\n%s", previous, current)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 2 {
		t.Fatalf("%d files kept", len(entries))
	}
}

func TestStatsDue(t *testing.T) {
	base := stats{source: capturing, client: attached, in: 100, out: 100}
	for _, tc := range []struct {
		change func(*stats)
		since  time.Duration
		want   bool
	}{
		{func(*stats) {}, 9 * time.Minute, false},
		{func(s *stats) { s.in, s.out = 9e9, 9e9 }, 9 * time.Minute, false},
		{func(*stats) {}, 10 * time.Minute, true},
		{func(s *stats) { s.client = detached }, time.Second, true},
		{func(s *stats) { s.source = absent }, time.Second, true},
		{func(s *stats) { s.overruns++ }, time.Second, true},
		{func(s *stats) { s.socketDropped++ }, time.Second, true},
		{func(s *stats) { s.dropped++ }, time.Second, true},
	} {
		cur := base
		tc.change(&cur)
		if got := statsDue(base, cur, tc.since); got != tc.want {
			t.Errorf("%+v after %v: %t", cur, tc.since, got)
		}
	}
	idle := stats{source: capturing, client: detached}
	busy := idle
	busy.dropped = 1e6
	if statsDue(idle, busy, time.Minute) {
		t.Error("frames dropped with no client counted as a change")
	}
}

func TestWakeLock(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"wake_lock", "wake_unlock"} {
		must(t, os.WriteFile(filepath.Join(dir, f), nil, 0o644))
	}
	read := func(f string) string {
		b, _ := os.ReadFile(filepath.Join(dir, f))
		return string(b)
	}
	waitFor := func(f string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for read(f) != "pcm-bridge\n" {
			if time.Now().After(deadline) {
				t.Fatalf("%s holds %q", f, read(f))
			}
			time.Sleep(time.Millisecond)
		}
		must(t, os.WriteFile(filepath.Join(dir, f), nil, 0o644))
	}
	r := newRing(1920)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go holdWakeLock(ctx, r, dir, done)
	// A lock left by a predecessor that died is released at start.
	waitFor("wake_unlock")
	if read("wake_lock") != "" {
		t.Fatal("took the lock with no client")
	}
	r.attach()
	waitFor("wake_lock")
	r.detach()
	waitFor("wake_unlock")
	r.attach()
	waitFor("wake_lock")
	cancel()
	<-done
	if read("wake_unlock") != "pcm-bridge\n" || read("wake_lock") != "" {
		t.Fatal("lock not released on exit")
	}

	// No wake lock files: one log line, no failure.
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	w := wakeLock{dir: filepath.Join(dir, "missing"), name: "pcm-bridge"}
	for range 3 {
		w.set(true)
		w.set(false)
	}
	if strings.Count(out.String(), "wake lock unavailable") != 1 || w.held {
		t.Fatal(out.String())
	}
}
