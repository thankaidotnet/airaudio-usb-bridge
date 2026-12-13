package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// meter keeps the peak of the last second per channel. add runs on the
// capture goroutine only: a running maximum per period, no allocation, and
// two atomic stores a second.
type meter struct {
	peak   [2]int
	frames int
	last   atomic.Uint32 // left<<16 | right, each 0 to 32768
	at     atomic.Int64  // when last was stored, in Unix nanoseconds
}

func (m *meter) add(frames []frame, rate int) {
	l, r := m.peak[0], m.peak[1]
	for _, f := range frames {
		l = max(l, magnitude(f[0]))
		r = max(r, magnitude(f[1]))
	}
	m.peak = [2]int{l, r}
	m.frames += len(frames)
	if m.frames >= rate {
		m.last.Store(uint32(l)<<16 | uint32(r))
		m.at.Store(time.Now().UnixNano())
		m.peak, m.frames = [2]int{}, 0
	}
}

// reset starts over for a newly opened source: no peaks until its first full second.
func (m *meter) reset() {
	m.peak, m.frames = [2]int{}, 0
	m.at.Store(0)
}

// peaks returns the last full second's peaks, if one ended recently.
func (m *meter) peaks(now time.Time) ([2]int, bool) {
	at := m.at.Load()
	if at == 0 || now.Sub(time.Unix(0, at)) > 2500*time.Millisecond {
		return [2]int{}, false
	}
	v := m.last.Load()
	return [2]int{int(v >> 16), int(v & 0xffff)}, true
}

// About -70 dBFS: above the dither some hosts add, below quiet game ambience.
const soundFloor = 10

// tenths gives a duration in milliseconds to 0.1 ms.
func tenths(d time.Duration) float64 { return math.Round(float64(d)/1e5) / 10 }

func dbfs(peak int) float64 {
	if peak == 0 {
		return -96
	}
	return math.Round(200*math.Log10(float64(peak)/32768)) / 10
}

// The field names are documented in README.md and must stay stable.
type statusReport struct {
	Version      string         `json:"version"`
	UptimeS      int64          `json:"uptime_s"`
	Gadget       gadgetReport   `json:"gadget"`
	Source       sourceReport   `json:"source"`
	Audio        audioReport    `json:"audio"`
	Client       clientReport   `json:"client"`
	Input        inputReport    `json:"input"`
	Stream       streamReport   `json:"stream"`
	Counters     countersReport `json:"counters"`
	Capabilities capsReport     `json:"capabilities"`
	Monitor      monitorReport  `json:"monitor"`
	Messages     []message      `json:"messages"`
}

// Active, ADB, Functions, Controller, ControllerState and HostConnected
// describe the port as it is, read at most a second earlier. Applied is
// what the daemon set up last and has not seen undone.
type gadgetReport struct {
	Requested       string   `json:"requested"`
	Active          string   `json:"active"`
	ADB             bool     `json:"adb"`
	Functions       []string `json:"functions"`
	Controller      string   `json:"controller"`
	ControllerState string   `json:"controller_state"`
	HostConnected   bool     `json:"host_connected"`
	Applied         string   `json:"applied"`
	Reapplies       int      `json:"reapplies"`
	Failures        int      `json:"failures"`
}

// Periods and BufferMS are what the card's driver accepted; QueueMS is the
// gadget's USB queue, which a buffer smaller than it cannot take in at once.
type sourceReport struct {
	State    string  `json:"state"`
	Kind     string  `json:"kind"`
	Card     string  `json:"card"`
	Rate     int     `json:"rate"`
	Period   int     `json:"period"`
	Periods  int     `json:"periods"`
	BufferMS float64 `json:"buffer_ms"`
	QueueMS  int     `json:"queue_ms"`
}

type audioReport struct {
	Present  bool      `json:"present"`
	PeakDBFS []float64 `json:"peak_dbfs"`
}

type clientReport struct {
	Attached  bool   `json:"attached"`
	Takeovers uint64 `json:"takeovers"`
}

// inputReport counts sound from the source that never arrived (gapMeter).
type inputReport struct {
	Gaps           uint64   `json:"gaps"`
	LostMS         uint64   `json:"lost_ms"`
	LastGapMS      int64    `json:"last_gap_ms"`
	LastGapAgeS    *float64 `json:"last_gap_age_s"`
	GapsLastMinute int      `json:"gaps_last_minute"`
	MaxLateMS      float64  `json:"max_late_ms_last_minute"`
}

// streamReport: the writer's stream against real time. offset_ms is how far
// the stream's length is ahead of the real time since the client attached
// (negative: behind), null while no client is attached.
type streamReport struct {
	OffsetMS      *float64 `json:"offset_ms"`
	PaddedMS      float64  `json:"padded_ms"`
	PaddedStalls  uint64   `json:"padded_stalls"`
	LateDroppedMS float64  `json:"late_dropped_ms"`
	LateDrops     uint64   `json:"late_drops"`
	WaitMS        float64  `json:"wait_ms"`
	SkippedMS     float64  `json:"skipped_ms"`
	DriftMS       *float64 `json:"drift_ms"`
}

type countersReport struct {
	FramesIn            uint64 `json:"frames_in"`
	FramesOut           uint64 `json:"frames_out"`
	FramesDropped       uint64 `json:"frames_dropped"`
	Overruns            uint64 `json:"overruns"`
	SocketFramesDropped uint64 `json:"socket_frames_dropped"`
}

type capsReport struct {
	UAC1Spk *bool `json:"uac1spk"`
	UAC2    *bool `json:"uac2"`
}

type message struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

type statusSource struct {
	started  time.Time
	ring     *ring
	gadget   *gadgetManager // nil with -gadget off
	usb      *usbObserver
	pick     *cardPicker
	rate     int
	requests int    // the gadget's USB queue, in ms
	pcmURL   string // what to enter in AirAudio
	marker   string // the kernel-module marker of the boot service, if any
	monitor  *monitor
	settings bool // the page has the Settings card

	markerFound atomic.Bool // set by checkMarker, off the request path
}

// checkMarker looks for the boot service's marker once, at start: it only
// changes when the user deletes it, and the message says to restart then.
func (s *statusSource) checkMarker() {
	found := false
	if s.marker != "" {
		_, err := os.Stat(s.marker)
		found = err == nil
	}
	s.markerFound.Store(found)
}

// usbView is what is on the USB port.
type usbView struct {
	functions              []string // function directories linked in the configuration
	udc, controller, state string   // bound controller, the controller looked at, and its state
	stuck                  bool     // a USB operation stopped returning
}

// usbObserver reads the port at most once a second, through the same
// bounded operations as the manager, so that a status request never waits
// long on the kernel.
type usbObserver struct {
	env      gadgetEnv
	patience time.Duration // how long a request waits for a fresh read; 250 ms if zero
	mu       sync.Mutex
	paths    gadgetPaths // used by one read at a time
	at       time.Time
	view     usbView
	pending  chan struct{} // closed when the read under way ends; nil when none is
}

// look returns a view of the port at most a second old. If the last one is
// older, it reads the port again in the background, one read at a time, and
// waits for that read for at most the patience (250 ms). Only a read that
// takes longer, such as a stuck one, makes it return the older view.
func (o *usbObserver) look(now time.Time) usbView {
	if o == nil {
		return usbView{}
	}
	o.mu.Lock()
	if !o.at.IsZero() && !now.Before(o.at) && now.Sub(o.at) < time.Second {
		v := o.view
		o.mu.Unlock()
		return v
	}
	if o.pending == nil {
		done := make(chan struct{})
		o.pending = done
		go func() {
			o.refresh(now)
			o.mu.Lock()
			o.pending = nil
			o.mu.Unlock()
			close(done)
		}()
	}
	pending := o.pending
	o.mu.Unlock()
	patience := o.patience
	if patience == 0 {
		patience = 250 * time.Millisecond
	}
	timer := time.NewTimer(patience)
	defer timer.Stop()
	select {
	case <-pending:
	case <-timer.C:
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.view
}

// refresh reads the port and keeps the result.
func (o *usbObserver) refresh(now time.Time) {
	v := o.read()
	o.mu.Lock()
	o.view, o.at = v, now
	o.mu.Unlock()
}

func (o *usbObserver) read() usbView {
	var v usbView
	if o.paths.config == "" {
		o.paths, _ = o.env.locate(nil)
	}
	if o.paths.config != "" {
		for _, l := range linkedFunctions(o.env.fs, o.paths.config) {
			v.functions = append(v.functions, l.function)
		}
		slices.Sort(v.functions)
		v.udc, _ = o.env.fs.Read(filepath.Join(o.paths.dir, "UDC"))
	}
	v.controller = v.udc
	if v.controller == "" {
		v.controller = o.paths.controller
	}
	v.state = o.env.controllerState(v.controller)
	if s, ok := o.env.fs.(interface{ Stuck() string }); ok {
		v.stuck = s.Stuck() != ""
	}
	return v
}

func (s *statusSource) report(now time.Time) statusReport {
	st := s.ring.snapshot()
	r := statusReport{Version: version, UptimeS: int64(now.Sub(s.started) / time.Second)}
	v := s.usb.look(now)
	r.Gadget = gadgetReport{Requested: "off", Active: "none", Applied: "none", Functions: append([]string{}, v.functions...),
		Controller: v.controller, ControllerState: v.state, HostConnected: v.state == "configured"}
	bound := v.udc != ""
	for _, fn := range []string{"uac1spk", "uac2"} {
		if bound && slices.Contains(v.functions, fn+".pcm") {
			r.Gadget.Active = fn
		}
	}
	r.Gadget.ADB = bound && slices.Contains(v.functions, "ffs.adb")
	var gs *gadgetState
	if s.gadget != nil {
		gs = s.gadget.state.Load()
		r.Gadget.Requested, r.Gadget.Reapplies, r.Gadget.Failures = gs.requested, gs.reapplies, gs.failures
		if gs.applied {
			r.Gadget.Applied = gs.function
		}
		r.Capabilities = capsReport{gs.uac1spk, gs.uac2}
	}
	r.Source.State = string(st.source)
	if info := s.ring.info.Load(); info != nil && st.source == capturing {
		r.Source.Kind, r.Source.Card, r.Source.Rate, r.Source.Period = info.kind, info.card, info.rate, info.period
		r.Source.Periods, r.Source.BufferMS = info.periods, tenths(duration(info.buffer, info.rate))
		if info.kind == "gadget" {
			r.Source.QueueMS = s.requests
		}
		if peaks, ok := s.ring.meter.peaks(now); ok {
			r.Audio.PeakDBFS = []float64{dbfs(peaks[0]), dbfs(peaks[1])}
			r.Audio.Present = max(peaks[0], peaks[1]) >= soundFloor
		}
	}
	r.Client.Attached, r.Client.Takeovers = st.client == attached, st.takeovers
	g := &s.ring.gaps
	r.Input = inputReport{Gaps: g.count.Load(), LostMS: g.lostUS.Load() / 1000, LastGapMS: g.lastUS.Load() / 1000,
		GapsLastMinute: g.lastMinute(now), MaxLateMS: tenths(g.maxLateness(now))}
	if at := g.lastAt.Load(); at != 0 {
		age := math.Round(float64(mono(now)-at)/1e8) / 10
		r.Input.LastGapAgeS = &age
	}
	r.Stream = streamReport{PaddedMS: tenths(st.padded), PaddedStalls: st.paddedStalls, LateDroppedMS: tenths(st.lateDropped),
		LateDrops: st.lateDrops, WaitMS: tenths(time.Duration(s.ring.waitNS.Load())), SkippedMS: tenths(st.skipped)}
	if end := s.ring.streamEnd.Load(); end != 0 {
		offset, drift := tenths(time.Duration(end-mono(now))), tenths(time.Duration(s.ring.driftNS.Load()))
		r.Stream.OffsetMS, r.Stream.DriftMS = &offset, &drift
	}
	r.Counters = countersReport{st.in, st.out, st.dropped, st.overruns, st.socketDropped}
	r.Monitor = s.monitor.report()
	r.Messages = s.messages(r, gs, v.stuck)
	return r
}

// messages lists, in plain words, what the user should act on.
func (s *statusSource) messages(r statusReport, gs *gadgetState, stuck bool) []message {
	list := []message{}
	add := func(code, text string) { list = append(list, message{code, text}) }
	adapter := r.Source.Kind == "adapter"
	usb := r.Gadget.Active != "none"
	if stuck || gs != nil && errors.Is(gs.problem, errStuck) {
		add("usb_stuck", "The phone's USB system stopped answering, so the bridge leaves USB alone. Restart the phone to use the speaker again.")
	} else if gs != nil && !adapter {
		no := func(b *bool) bool { return b != nil && !*b }
		switch {
		case gs.other != "":
			add("usb_mode_other", "USB is set to "+modeName(gs.other)+" on the phone, so the speaker is off. Switch USB back to No data transfer to use it.")
		case errors.Is(gs.problem, errNotRoot):
			add("not_root", "The bridge is not running as root, so it cannot set up USB.")
		case errors.Is(gs.problem, errNoFunction):
			add("no_usb_speaker", "This phone cannot be a USB speaker. A USB audio input plugged into the phone, such as an optical adapter, still works.")
		case gs.function == "uac2" && no(gs.uac1spk), gs.requested == "uac1spk" && no(gs.uac1spk):
			add("no_console_speaker", "This phone cannot be a console speaker. Mac, PC and iPad work. For a console, use an optical adapter.")
		case errors.Is(gs.problem, errNoGadget), errors.Is(gs.problem, errNoController), gs.problem != nil && gs.uac2 == nil:
			add("no_usb_settings", "This phone does not let the bridge set up USB. A USB audio input plugged into the phone, such as an optical adapter, still works.")
		case gs.problem != nil:
			add("usb_setup_failed", "Setting up the USB speaker failed ("+gs.problem.Error()+"). The bridge tries again.")
		}
	}
	if gs != nil && !adapter {
		if usb && !r.Gadget.HostConnected {
			add("no_host", "No console or computer is connected to the USB port.")
		}
		if usb && r.Gadget.ADB {
			text := "USB debugging is on, so the phone also offers adb on the cable. If a console does not accept the speaker, turn USB debugging off."
			if s.settings {
				text = "USB debugging is on, so the phone also offers adb on the cable. If a console does not accept the speaker, set \"adb, the developer connection, on the cable\" to Never under Settings below, or turn USB debugging off."
			}
			add("adb_on", text)
		}
	}
	if r.Gadget.HostConnected && !adapter && r.Source.State == string(capturing) && !r.Audio.Present {
		add("no_sound", "Connected, but no sound is arriving. Check the sound output setting on the console or computer.")
	}
	if r.Source.QueueMS > 0 && r.Source.BufferMS > 0 && r.Source.BufferMS < float64(r.Source.QueueMS) {
		add("small_buffer", fmt.Sprintf("This phone's sound driver holds only %g ms of sound, less than the %d ms the USB connection can deliver at once, so sound may click when the phone is busy.", r.Source.BufferMS, r.Source.QueueMS))
	}
	if n := r.Input.GapsLastMinute; n >= 3 {
		add("input_gaps", fmt.Sprintf("Sound from the console or computer arrived with gaps: %d in the last minute. The phone is too busy to take all of it in. Close apps that work hard in the background, and keep the phone cool.", n))
	}
	for _, id := range s.pick.refusedPresent() {
		add("adapter_refused", fmt.Sprintf("The USB audio input %s does not offer %d Hz stereo sound, so it cannot be used.", id, s.rate))
	}
	if r.Source.State != string(capturing) && (usb || gs == nil) {
		add("no_source", "Waiting for a sound card to read from.")
	}
	if s.markerFound.Load() {
		add("kmod_skipped", "The console speaker part was not loaded at this start: its last load never finished and may have taken the phone down. Delete "+s.marker+" or install the module again, then restart the phone to try again.")
	}
	if r.Audio.Present && !r.Client.Attached {
		add("no_reader", "Sound is arriving, but AirAudio is not reading it. In AirAudio, choose Stream URL and enter "+s.pcmURL)
	}
	return list
}

// localHost accepts the Host header that a browser or app on the phone
// sends: 127.0.0.1 or localhost, with this server's port or none. A web page
// that points its own name at 127.0.0.1 (DNS rebinding) sends its own name.
func localHost(req *http.Request) bool {
	host, port, err := net.SplitHostPort(req.Host)
	if err != nil {
		host, port = req.Host, ""
	}
	if host != "127.0.0.1" && !strings.EqualFold(host, "localhost") {
		return false
	}
	if port == "" {
		return true
	}
	local, ok := req.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return false
	}
	_, own, err := net.SplitHostPort(local.String())
	return err == nil && port == own
}

//go:embed status.html
var statusPage []byte

// site answers only requests addressed to this server by name, then serves
// the status page and JSON and hands every other path to the audio endpoint
// untouched. Both status paths are read-only, and answer at most limit
// requests a second together (429 beyond), so that a flood of them costs
// little; nil means no limit.
type site struct {
	pcm    http.Handler
	status *statusSource
	limit  *rateLimit
	// The settings (nil without -config) and the report, each under its
	// own, lower limit.
	settings      *settingsSource
	report        *reportSource
	settingsLimit *rateLimit
	reportLimit   *rateLimit
}

// rateLimit is a token bucket: up to per requests in a second, refilled evenly.
type rateLimit struct {
	mu     sync.Mutex
	per    float64
	tokens float64
	last   time.Time
}

func newRateLimit(per int) *rateLimit { return &rateLimit{per: float64(per), tokens: float64(per)} }

func (l *rateLimit) allow(now time.Time) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() {
		l.tokens = min(l.per, l.tokens+now.Sub(l.last).Seconds()*l.per)
	}
	l.last = now
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

func (s *site) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !localHost(req) {
		http.Error(w, "use http://127.0.0.1 or http://localhost", http.StatusForbidden)
		return
	}
	var body []byte
	h := w.Header()
	switch req.URL.Path {
	case "/v1/settings", "/v1/report":
		s.serveSlow(w, req)
		return
	case "/":
		body = statusPage
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
	case "/v1/status":
		h.Set("Content-Type", "application/json")
	default:
		s.pcm.ServeHTTP(w, req)
		return
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		h.Set("Allow", "HEAD, GET")
		http.Error(w, "use GET or HEAD", http.StatusMethodNotAllowed)
		return
	}
	if !s.limit.allow(time.Now()) {
		h.Set("Retry-After", "1")
		http.Error(w, "too many status requests", http.StatusTooManyRequests)
		return
	}
	if body == nil {
		var err error
		if body, err = json.Marshal(s.status.report(time.Now())); err != nil {
			http.Error(w, "the status could not be encoded: "+err.Error(), http.StatusInternalServerError)
			return
		}
		body = append(body, '\n')
	}
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if req.Method == http.MethodGet {
		w.Write(body)
	}
}

// serveSlow answers /v1/settings (read, and change with POST) and
// /v1/report (read), each at most slowPerSecond requests a second.
func (s *site) serveSlow(w http.ResponseWriter, req *http.Request) {
	settings := req.URL.Path == "/v1/settings"
	if settings && s.settings == nil || !settings && s.report == nil {
		http.NotFound(w, req)
		return
	}
	allow := "HEAD, GET"
	if settings {
		allow = "HEAD, GET, POST"
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead && !(settings && req.Method == http.MethodPost) {
		w.Header().Set("Allow", allow)
		http.Error(w, "use "+allow, http.StatusMethodNotAllowed)
		return
	}
	limit := s.reportLimit
	if settings {
		limit = s.settingsLimit
	}
	if !limit.allow(time.Now()) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	if req.Method == http.MethodPost {
		s.settings.change(w, req)
		return
	}
	var body []byte
	h := w.Header()
	if settings {
		var err error
		if body, err = json.Marshal(s.settings.report()); err != nil {
			http.Error(w, "the settings could not be encoded: "+err.Error(), http.StatusInternalServerError)
			return
		}
		body = append(body, '\n')
		h.Set("Content-Type", "application/json")
	} else {
		body = s.report.text(s.status, time.Now())
		h.Set("Content-Type", "text/plain; charset=utf-8")
	}
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if req.Method == http.MethodGet {
		w.Write(body)
	}
}
