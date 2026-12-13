package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// restartCode is the exit status that tells service.sh to start the bridge
// again at once, without its back-off: the settings have just changed.
const restartCode = 75

var errRestart = errors.New("restarting with the new settings")

var (
	gadgetValues  = []string{"auto", "uac1spk", "uac2", "off"}
	adbValues     = []string{"auto", "keep", "off"}
	monitorValues = []string{"off", "on"}
	requestsRE    = regexp.MustCompile(`^([1-9]|[1-5][0-9]|6[0-4])$`)
	waitRE        = regexp.MustCompile(`^([2-5][0-9]|6[0-4])$`)
)

// moduleConfig is what service.sh takes from the module's config file.
type moduleConfig struct{ gadget, adb, requests, wait, monitor string }

// parseConfig reads the config file exactly as read_config in service.sh
// does: only these keys with these values, the last valid line of each
// wins, quotes around a value are taken off, a CR at a line's end ignored,
// and a wait beyond the queue dropped.
func parseConfig(text string) moduleConfig {
	c := moduleConfig{gadget: "auto", adb: "auto", requests: "64", monitor: "off"}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		if len(value) >= 2 && (value[0] == '"' && value[len(value)-1] == '"' || value[0] == '\'' && value[len(value)-1] == '\'') {
			value = value[1 : len(value)-1]
		}
		switch {
		case key == "GADGET" && slices.Contains(gadgetValues, value):
			c.gadget = value
		case key == "ADB" && slices.Contains(adbValues, value):
			c.adb = value
		case key == "REQUESTS" && requestsRE.MatchString(value):
			c.requests = value
		case key == "WAIT" && waitRE.MatchString(value):
			c.wait = value
		case key == "MONITOR" && slices.Contains(monitorValues, value):
			c.monitor = value
		}
	}
	if w, _ := strconv.Atoi(c.wait); w > 20 && c.wait != "" {
		if r, _ := strconv.Atoi(c.requests); w > r {
			c.wait = ""
		}
	}
	return c
}

// setting is one key of the config file and its new value.
type setting struct{ key, value string }

// rewriteConfig sets the keys given in the config file's text and keeps
// every other line as it is, comments and unknown lines included: the first
// line of each key takes the new value, later ones go. Keys not in the file
// are added at its end, in the order given.
func rewriteConfig(text string, set ...setting) string {
	values := map[string]string{}
	for _, s := range set {
		values[s.key] = s.value
	}
	var out strings.Builder
	for _, raw := range strings.SplitAfter(text, "\n") {
		if raw == "" {
			continue
		}
		key, _, found := strings.Cut(strings.TrimRight(raw, "\r\n"), "=")
		if v, ok := values[key]; found && ok {
			if v != "" {
				fmt.Fprintf(&out, "%s=%s\n", key, v)
				values[key] = ""
			}
			continue
		}
		out.WriteString(raw)
		if !strings.HasSuffix(raw, "\n") {
			out.WriteByte('\n')
		}
	}
	for _, s := range set {
		if v := values[s.key]; v != "" {
			fmt.Fprintf(&out, "%s=%s\n", s.key, v)
			values[s.key] = ""
		}
	}
	return out.String()
}

// writeFileAtomic replaces path with data through a temporary file in the
// same directory, flushed before the rename, so that a crash leaves either
// the old file or the new one.
func writeFileAtomic(path string, data []byte) error {
	// A config file that is a symbolic link is written where it points:
	// the link stays, and the file it names is replaced.
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// settingsSource serves the settings of the status page: the speaker type
// and adb on the cable, which rewrite the module's config file and restart
// the bridge through service.sh, and "Play on this phone", which is saved
// in the same file and applied at once, without a restart.
type settingsSource struct {
	path        string
	token       string
	gadget, adb string                       // what this run was started with
	caps        func() (uac1spk, uac2 *bool) // nil: not known (-gadget off)
	restart     func()
	started     time.Time
	monitor     *monitor // nil: no player in this run
	// mu holds a change from reading the file to applying it, so that the
	// file and the running switch never disagree after changes at once.
	mu sync.Mutex
}

// settingsCooldown: a change is refused this long after the bridge started,
// so that a program changing the settings in a loop restarts it at most
// every few seconds (service.sh also waits after 3 starts in a minute). A
// person needs longer than this to look at the page and choose again.
var settingsCooldown = 5 * time.Second // a test shortens it

func newSettingsSource(path, gadget, adb string, restart func()) *settingsSource {
	var b [16]byte
	rand.Read(b[:])
	removeTemporaries(path)
	return &settingsSource{path: path, token: hex.EncodeToString(b[:]), gadget: gadget, adb: adb, restart: restart, started: time.Now()}
}

// removeTemporaries deletes what a crash in the middle of writeFileAtomic
// left next to the config file.
func removeTemporaries(path string) {
	old, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".config-*"))
	for _, f := range old {
		os.Remove(f)
	}
}

type settingsReport struct {
	Gadget    string              `json:"gadget"`
	ADB       string              `json:"adb"`
	Monitor   string              `json:"monitor"`
	Running   map[string]string   `json:"running"` // monitor: as it is now
	Offer     map[string][]string `json:"offer"`
	Unchecked []string            `json:"unchecked"` // speaker types offered though not yet checked on this phone
	// Whether this phone can play the sound itself, and if not why.
	MonitorAvailable bool   `json:"monitor_available"`
	MonitorReason    string `json:"monitor_reason"`
	Token            string `json:"token"`
}

func (s *settingsSource) config() moduleConfig {
	text, _ := os.ReadFile(s.path)
	return parseConfig(string(text))
}

// offer lists the speaker types this phone can be: one known not to work is
// left out, one not checked yet (the speaker is off) is offered and said so.
func (s *settingsSource) offer() (gadget, unchecked []string) {
	var uac1spk, uac2 *bool
	if s.caps != nil {
		uac1spk, uac2 = s.caps()
	}
	gadget = []string{"auto"}
	for _, c := range []struct {
		name string
		can  *bool
	}{{"uac1spk", uac1spk}, {"uac2", uac2}} {
		if c.can == nil {
			unchecked = append(unchecked, c.name)
		}
		if c.can == nil || *c.can {
			gadget = append(gadget, c.name)
		}
	}
	return append(gadget, "off"), unchecked
}

func (s *settingsSource) report() settingsReport {
	c := s.config()
	gadget, unchecked := s.offer()
	m := s.monitor.report()
	running := "off"
	if m.Wanted {
		running = "on"
	}
	reason := ""
	if !m.Available {
		reason = m.LastError
	}
	return settingsReport{Gadget: c.gadget, ADB: c.adb, Monitor: c.monitor, Running: map[string]string{"gadget": s.gadget, "adb": s.adb, "monitor": running},
		Offer: map[string][]string{"gadget": gadget, "adb": adbValues, "monitor": monitorValues}, Unchecked: append([]string{}, unchecked...),
		MonitorAvailable: m.Available, MonitorReason: reason, Token: s.token}
}

// ownOrigin accepts no Origin (an app) or this server's own, as a page from
// it sends; a page from anywhere else sends its own.
func ownOrigin(req *http.Request) bool {
	origin := req.Header.Get("Origin")
	if origin == "" {
		return true
	}
	local, ok := req.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return false
	}
	_, port, err := net.SplitHostPort(local.String())
	return err == nil && (origin == "http://127.0.0.1:"+port || origin == "http://localhost:"+port)
}

// change checks a request to change the settings and writes them. With the
// speaker type and adb it answers and then restarts the bridge; with "Play on
// this phone" alone it applies that at once and answers, without a restart.
func (s *settingsSource) change(w http.ResponseWriter, req *http.Request) {
	if wait := settingsCooldown - time.Since(s.started); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
		http.Error(w, "the bridge has just started: try again in a few seconds", http.StatusServiceUnavailable)
		return
	}
	if !ownOrigin(req) {
		http.Error(w, "not from this page", http.StatusForbidden)
		return
	}
	if t, _, err := mime.ParseMediaType(req.Header.Get("Content-Type")); err != nil || t != "application/json" {
		http.Error(w, "send JSON", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		Gadget, ADB, Monitor *string
		Token                string
	}
	// The body comes within 2 s or the connection goes.
	http.NewResponseController(w).SetReadDeadline(time.Now().Add(2 * time.Second))
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.Token), []byte(s.token)) != 1 {
		http.Error(w, "wrong token: load the settings again", http.StatusForbidden)
		return
	}
	live := body.Gadget == nil && body.ADB == nil
	if live && body.Monitor == nil || !live && (body.Gadget == nil || body.ADB == nil) ||
		body.Gadget != nil && !slices.Contains(gadgetValues, *body.Gadget) || body.ADB != nil && !slices.Contains(adbValues, *body.ADB) ||
		body.Monitor != nil && !slices.Contains(monitorValues, *body.Monitor) {
		http.Error(w, "unknown setting", http.StatusBadRequest)
		return
	}
	if body.Monitor != nil && s.monitor == nil {
		http.Error(w, "this bridge has no player", http.StatusConflict)
		return
	}
	if offer, _ := s.offer(); !live && !slices.Contains(offer, *body.Gadget) {
		http.Error(w, "this phone cannot be that kind of speaker", http.StatusConflict)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var set []setting
	if !live {
		set = append(set, setting{"GADGET", *body.Gadget}, setting{"ADB", *body.ADB})
	}
	if body.Monitor != nil {
		set = append(set, setting{"MONITOR", *body.Monitor})
	}
	text, err := os.ReadFile(s.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		http.Error(w, "cannot read the settings: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := writeFileAtomic(s.path, []byte(rewriteConfig(string(text), set...))); err != nil {
		http.Error(w, "cannot save the settings: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if live {
		s.monitor.set(*body.Monitor == "on")
		log.Printf("settings changed to MONITOR=%s; applied without a restart", *body.Monitor)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "{\"restarting\":false,\"monitor\":%q}\n", *body.Monitor)
		return
	}
	log.Printf("settings changed to GADGET=%s ADB=%s; restarting", *body.Gadget, *body.ADB)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	io.WriteString(w, "{\"restarting\":true}\n")
	http.NewResponseController(w).Flush()
	// After the answer has gone out.
	time.AfterFunc(100*time.Millisecond, s.restart)
}

// phoneInfo is read once at start: getprop runs on the child starter.
type phoneInfo struct {
	model, android, kernel string
	paths                  gadgetPaths
	unusable               error
}

// reportSource writes the text behind "Copy report".
type reportSource struct {
	env      gadgetEnv
	asound   string
	logFile  string
	settings *settingsSource // nil without -config
	phone    atomic.Pointer[phoneInfo]
}

// phoneOnce reads the phone's facts the first time they are read in full:
// at start, unless the gadget is off, when the daemon runs no getprop until
// a report is asked for. A read without properties is used for that report
// only and not kept, so the next report tries again.
func (r *reportSource) phoneOnce() *phoneInfo {
	if p := r.phone.Load(); p != nil {
		return p
	}
	p, _ := r.learn()
	return p
}

// learn reads the phone's facts and keeps them unless the model and the
// Android version both came back empty: getprop can give nothing (past its
// deadline, and until 0.5.0 also when it ran at the same moment as the gadget
// manager's, as at start), and 0.4.2 to 0.5.0 kept that empty read for good.
func (r *reportSource) learn() (*phoneInfo, bool) {
	props := r.env.props()
	p := &phoneInfo{model: strings.TrimSpace(props["ro.product.manufacturer"] + " " + props["ro.product.model"])}
	if v := props["ro.build.version.release"]; v != "" {
		p.android = "Android " + v + " (SDK " + props["ro.build.version.sdk"] + ")"
	}
	p.kernel, _ = readAttr(r.env.osRelease)
	p.paths, p.unusable = r.env.locate(props)
	if p.model == "" && p.android == "" {
		return p, false
	}
	r.phone.Store(p)
	return p, true
}

// learnAtStart reads the phone's facts once the gadget manager's first
// getprop is out of the way: up to five tries, two seconds apart.
func (r *reportSource) learnAtStart(ctx context.Context) {
	for try := 0; try < 5; try++ {
		if r.phone.Load() != nil {
			return
		}
		if _, ok := r.learn(); ok {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(learnRetry):
		}
	}
}

// learnRetry: the wait between two reads of the phone's facts at start.
var learnRetry = 2 * time.Second

// reportLimit keeps the text short enough for a chat message.
const reportLimit = 6000

func (r *reportSource) text(st *statusSource, now time.Time) []byte {
	var b bytes.Buffer
	b.WriteString("AirAudio USB bridge report. It holds the bridge's version, the phone model, the Android and kernel versions, the phone check, the bridge's status, its settings and the last lines of its log. It holds no serial numbers, no addresses and no account names.\n\n")
	p := r.phoneOnce()
	fmt.Fprintf(&b, "Bridge: %s\nPhone: %s\nSystem: %s\nKernel: %s\n\n", version, orUnknown(p.model), orUnknown(p.android), orUnknown(p.kernel))
	f := checkFacts{release: p.kernel, root: r.env.root, paths: p.paths, unusable: p.unusable}
	if st.gadget != nil {
		gs := st.gadget.state.Load()
		f.uac1spk, f.uac2 = gs.uac1spk, gs.uac2
	}
	f.look(r.env, r.asound)
	writeCheck(&b, f)
	if status, err := json.Marshal(st.report(now)); err != nil {
		fmt.Fprintf(&b, "\nStatus: could not be encoded: %v\n", err)
	} else {
		fmt.Fprintf(&b, "\nStatus: %s\n", status)
	}
	if r.settings != nil {
		c := r.settings.config()
		fmt.Fprintf(&b, "\nSettings: GADGET=%s ADB=%s REQUESTS=%s WAIT=%s MONITOR=%s (running: GADGET=%s ADB=%s MONITOR=%s)\n", c.gadget, c.adb, c.requests, cmp.Or(c.wait, "default"), c.monitor,
			r.settings.gadget, r.settings.adb, r.settings.report().Running["monitor"])
	}
	lines := r.logTail(20)
	for len(lines) > 0 && b.Len()+len(strings.Join(lines, "\n")) > reportLimit-40 {
		lines = lines[1:]
	}
	// Go on Android cannot read the phone's time zone, so there the log is
	// in UTC, while service.log is in local time.
	fmt.Fprintf(&b, "\nLog, last %d lines (times in %s):\n%s\n", len(lines), now.Format("MST"), strings.Join(lines, "\n"))
	return b.Bytes()
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// logTail is the last n lines of the bridge's log, each cut to 200 bytes.
func (r *reportSource) logTail(n int) []string {
	if r.logFile == "" {
		return nil
	}
	f, err := os.Open(r.logFile)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, 16<<10)
	if fi, err := f.Stat(); err == nil && fi.Size() > int64(len(buf)) {
		f.Seek(fi.Size()-int64(len(buf)), io.SeekStart)
	}
	k, _ := io.ReadFull(f, buf)
	lines := strings.Split(strings.TrimRight(string(buf[:k]), "\n"), "\n")
	if k == len(buf) && len(lines) > 0 {
		lines = lines[1:] // the first one is cut
	}
	lines = lines[max(0, len(lines)-n):]
	for i, l := range lines {
		if len(l) > 200 {
			lines[i] = l[:200] + "…"
		}
	}
	return lines
}
