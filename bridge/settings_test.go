package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The config file a person may have written: comments, unknown lines, CRLF,
// quotes, a repeated key, lines that service.sh ignores.
const handWritten = "# my settings\r\nGADGET=\"uac2\"\r\nNOPE=1\r\n\r\nGADGET = off\r\nREQUESTS=32\r\nWAIT=30\r\nADB=keep\r\nADB=off\r\n# end"

func TestConfigParseAndRewrite(t *testing.T) {
	c := parseConfig(handWritten)
	if c != (moduleConfig{gadget: "uac2", adb: "off", requests: "32", wait: "30", monitor: "off"}) {
		t.Fatalf("parsed %+v", c)
	}
	if c := parseConfig("REQUESTS=16\nWAIT=40\n"); c.wait != "" {
		t.Fatalf("a wait beyond the queue kept: %+v", c)
	}
	out := rewriteConfig(handWritten, setting{"GADGET", "uac1spk"}, setting{"ADB", "auto"})
	want := "# my settings\r\nGADGET=uac1spk\nNOPE=1\r\n\r\nGADGET = off\r\nREQUESTS=32\r\nWAIT=30\r\nADB=auto\n# end\n"
	if out != want {
		t.Fatalf("rewritten:\n%q\nwant\n%q", out, want)
	}
	if c := parseConfig(out); c != (moduleConfig{gadget: "uac1spk", adb: "auto", requests: "32", wait: "30", monitor: "off"}) {
		t.Fatalf("rewritten file reads %+v", c)
	}
	if out := rewriteConfig("", setting{"GADGET", "off"}, setting{"ADB", "keep"}); out != "GADGET=off\nADB=keep\n" {
		t.Fatalf("new file %q", out)
	}
}

type settingsServer struct {
	base, path string
	restarts   atomic.Int32
}

// startSettings serves the site with settings over the config file text,
// for a phone that can be a computer speaker but not a console speaker.
func startSettings(t *testing.T, text string, limit *rateLimit) *settingsServer {
	s := &settingsServer{path: filepath.Join(t.TempDir(), "config")}
	if text != "" {
		must(t, os.WriteFile(s.path, []byte(text), 0o600))
	}
	l, err := listen("127.0.0.1:0")
	must(t, err)
	no, yes := false, true
	set := newSettingsSource(s.path, "uac2", "off", func() { s.restarts.Add(1) })
	set.started = time.Time{} // long ago: no cooldown
	set.caps = func() (*bool, *bool) { return &no, &yes }
	r := newRing(1920)
	st := &statusSource{started: time.Now(), ring: r, rate: 48000, pick: newCardPicker()}
	logFile := filepath.Join(t.TempDir(), "pcm-bridge.log")
	var lines strings.Builder
	for i := range 100 {
		lines.WriteString("2026/12/11 10:00:00 line " + strings.Repeat("x", i*7) + " number " + string(rune('a'+i%26)) + "\n")
	}
	lines.WriteString("2026/12/11 10:00:01 the last line\n")
	must(t, os.WriteFile(logFile, []byte(lines.String()), 0o600))
	env := gadgetEnv{props: func() map[string]string {
		return map[string]string{"ro.product.manufacturer": "Xiaomi", "ro.product.model": "Redmi Note 10 Pro", "ro.build.version.release": "13",
			"ro.build.version.sdk": "33", "ro.serialno": "SERIAL12345", "persist.sys.timezone": "Somewhere/Town"}
	}, osRelease: filepath.Join(t.TempDir(), "osrelease"), unsupported: errors.New("no gadget here")}
	must(t, os.WriteFile(env.osRelease, []byte("4.14.284-VantomKernel\n"), 0o600))
	rep := &reportSource{env: env, asound: t.TempDir(), logFile: logFile, settings: set}
	srv := &http.Server{Handler: &site{&endpoint{r, 48000, nil}, st, nil, set, rep, limit, limit}}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	s.base = "http://" + l.Addr().String()
	return s
}

func (s *settingsServer) read(t *testing.T) settingsReport {
	t.Helper()
	res, err := http.Get(s.base + "/v1/settings")
	must(t, err)
	defer res.Body.Close()
	var r settingsReport
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json" || json.NewDecoder(res.Body).Decode(&r) != nil {
		t.Fatalf("GET /v1/settings: %s", res.Status)
	}
	return r
}

func (s *settingsServer) post(t *testing.T, body, contentType, origin string) int {
	t.Helper()
	req, err := http.NewRequest("POST", s.base+"/v1/settings", strings.NewReader(body))
	must(t, err)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	res, err := http.DefaultClient.Do(req)
	must(t, err)
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode
}

// Reading offers only what the phone can be; a change needs JSON, this
// page's Origin or none, the token from the read and a setting the phone
// can do; then the file is rewritten, other lines kept, and the bridge
// restarts. Anything else leaves the file and the bridge alone.
func TestSettingsChange(t *testing.T) {
	s := startSettings(t, handWritten, nil)
	r := s.read(t)
	if r.Gadget != "uac2" || r.ADB != "off" || !slices.Equal(r.Offer["gadget"], []string{"auto", "uac2", "off"}) ||
		!slices.Equal(r.Offer["adb"], []string{"auto", "keep", "off"}) || len(r.Token) != 32 || len(r.Unchecked) != 0 {
		t.Fatalf("%+v", r)
	}
	good := `{"gadget":"auto","adb":"keep","token":"` + r.Token + `"}`
	own := strings.Replace(s.base, "127.0.0.1", "localhost", 1)
	for _, tc := range []struct {
		name, body, contentType, origin string
		want                            int
	}{
		{"no token", `{"gadget":"auto","adb":"keep"}`, "application/json", "", 403},
		{"wrong token", `{"gadget":"auto","adb":"keep","token":"00000000000000000000000000000000"}`, "application/json", "", 403},
		{"foreign page", good, "application/json", "http://evil.example", 403},
		{"another port", good, "application/json", "http://127.0.0.1:1", 403},
		{"a form", "gadget=auto&adb=keep&token=" + r.Token, "application/x-www-form-urlencoded", "", 415},
		{"plain text", good, "text/plain", "", 415},
		{"what the phone cannot be", `{"gadget":"uac1spk","adb":"keep","token":"` + r.Token + `"}`, "application/json", "", 409},
		{"unknown value", `{"gadget":"uac3","adb":"keep","token":"` + r.Token + `"}`, "application/json", "", 400},
		{"unknown field", `{"gadget":"auto","adb":"keep","token":"` + r.Token + `","x":1}`, "application/json", "", 400},
		{"a line in a value", `{"gadget":"auto\nREQUESTS=1","adb":"keep","token":"` + r.Token + `"}`, "application/json", "", 400},
		{"Origin null", good, "application/json", "null", 403},
	} {
		if got := s.post(t, tc.body, tc.contentType, tc.origin); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
	before, _ := os.Stat(s.path)
	if text, _ := os.ReadFile(s.path); string(text) != handWritten || s.restarts.Load() != 0 {
		t.Fatalf("refused changes touched the file or restarted: %q, %d restarts", text, s.restarts.Load())
	}
	if got := s.post(t, good, "application/json; charset=utf-8", own); got != 202 {
		t.Fatalf("change from this page: %d", got)
	}
	text, _ := os.ReadFile(s.path)
	if c := parseConfig(string(text)); c != (moduleConfig{gadget: "auto", adb: "keep", requests: "32", wait: "30", monitor: "off"}) || !strings.Contains(string(text), "NOPE=1\r\n") || !strings.HasPrefix(string(text), "# my settings\r\n") {
		t.Fatalf("file after the change: %q", text)
	}
	for deadline := time.Now().Add(2 * time.Second); s.restarts.Load() != 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no restart after the change")
		}
	}
	if fi, err := os.Stat(s.path); err != nil || fi.Mode().Perm() != 0o600 || os.SameFile(fi, before) {
		t.Fatalf("file after the change: %v %v, the same file as before %t (want a new one renamed into place)", fi.Mode(), err, os.SameFile(fi, before))
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(s.path), ".config-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// The status paths stay read-only; the settings do not exist without
// -config; the settings and the report share a low limit.
func TestSettingsGuards(t *testing.T) {
	s := startSettings(t, "", newRateLimit(slowPerSecond))
	for _, path := range []string{"/v1/settings", "/v1/report"} {
		req, err := http.NewRequest("GET", s.base+path, nil)
		must(t, err)
		req.Host = "evil.example"
		res, err := http.DefaultClient.Do(req)
		must(t, err)
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s with another Host: %d", path, res.StatusCode)
		}
	}
	for _, path := range []string{"/", "/v1/status", "/v1/report"} {
		res, err := http.Post(s.base+path, "application/json", strings.NewReader("{}"))
		must(t, err)
		res.Body.Close()
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d", path, res.StatusCode)
		}
	}
	limited := 0
	for range 6 {
		res, err := http.Get(s.base + "/v1/settings")
		must(t, err)
		res.Body.Close()
		if res.StatusCode == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Error("6 settings requests at once, none refused")
	}

	l, err := listen("127.0.0.1:0")
	must(t, err)
	srv := &http.Server{Handler: &site{&endpoint{newRing(1920), 48000, nil}, &statusSource{started: time.Now(), ring: newRing(1920), rate: 48000}, nil, nil, nil, nil, nil}}
	go srv.Serve(l)
	defer srv.Close()
	res, err := http.Get("http://" + l.Addr().String() + "/v1/settings")
	must(t, err)
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("settings without -config: %d", res.StatusCode)
	}
}

// The report: what it says it holds, short, and nothing that identifies the
// person: the serial number and the time zone in the properties stay out.
func TestReport(t *testing.T) {
	s := startSettings(t, handWritten, nil)
	res, err := http.Get(s.base + "/v1/report")
	must(t, err)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	text := string(b)
	for _, want := range []string{"It holds no serial numbers, no addresses and no account names.", "Bridge: " + version, "Phone: Xiaomi Redmi Note 10 Pro",
		"System: Android 13 (SDK 33)", "Kernel: 4.14.284-VantomKernel", "Computer speaker (uac2) can be created:", "Status: {\"version\"",
		"Settings: GADGET=uac2 ADB=off REQUESTS=32 WAIT=30 MONITOR=off (running: GADGET=uac2 ADB=off MONITOR=off)", "the last line"} {
		if !strings.Contains(text, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	if strings.Contains(text, s.read(t).Token) {
		t.Fatal("the report holds the settings token")
	}
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/plain; charset=utf-8" || len(b) > reportLimit ||
		strings.Contains(text, "SERIAL12345") || strings.Contains(text, "Somewhere") || strings.Contains(text, "NOPE") {
		t.Fatalf("%s, %d bytes:\n%s", res.Status, len(b), text)
	}
}

// Through run: a change answers, then run returns errRestart, which main
// turns into the exit code service.sh restarts at once on.
func TestRunRestartsAfterChange(t *testing.T) {
	quietLog(t)
	path := filepath.Join(t.TempDir(), "config")
	must(t, os.WriteFile(path, []byte("ADB=off\n"), 0o600))
	l, err := listen("127.0.0.1:0")
	must(t, err)
	c := defaults()
	c.addr, c.kind, c.configFile = l.Addr().String(), "tone", path
	l.Close()
	defer func(d time.Duration) { settingsCooldown = d }(settingsCooldown)
	settingsCooldown = 0
	errc := make(chan error, 1)
	env := newFakePhone(t, "uac2").env
	go func() { errc <- run(context.Background(), c, env) }()
	s := &settingsServer{base: "http://" + c.addr, path: path}
	var r settingsReport
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if res, err := http.Get(s.base + "/v1/settings"); err == nil {
			json.NewDecoder(res.Body).Decode(&r)
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no settings")
		}
	}
	// -gadget off: nothing checked, both speaker types offered and said so.
	if !slices.Equal(r.Offer["gadget"], gadgetValues) || !slices.Equal(r.Unchecked, []string{"uac1spk", "uac2"}) || r.Running["gadget"] != "off" {
		t.Fatalf("%+v", r)
	}
	time.Sleep(600 * time.Millisecond)
	if got := s.post(t, `{"gadget":"uac2","adb":"auto","token":"`+r.Token+`"}`, "application/json", ""); got != 202 {
		t.Fatalf("change: %d", got)
	}
	select {
	case err := <-errc:
		if !errors.Is(err, errRestart) {
			t.Fatalf("run returned %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run did not return after the change")
	}
	if text, _ := os.ReadFile(path); string(text) != "ADB=auto\nGADGET=uac2\n" {
		t.Fatalf("config %q", text)
	}
}

// A change is refused for a while after the bridge started, so that a loop
// of changes cannot restart it back to back.
func TestSettingsCooldown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	set := newSettingsSource(path, "auto", "auto", func() { t.Error("restarted") })
	req := httptest.NewRequest("POST", "/v1/settings", strings.NewReader(`{"gadget":"off","adb":"off","token":"`+set.token+`"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	set.change(w, req)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("change right after the start: %d", w.Code)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("the file was written")
	}
}

// A body announced and not sent does not hold the connection.
func TestSettingsBodyDeadline(t *testing.T) {
	s := startSettings(t, "", nil)
	conn, err := net.Dial("tcp4", strings.TrimPrefix(s.base, "http://"))
	must(t, err)
	defer conn.Close()
	fmt.Fprintf(conn, "POST /v1/settings HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{")
	start := time.Now()
	conn.SetReadDeadline(start.Add(10 * time.Second))
	io.Copy(io.Discard, conn) // until the server answers and closes
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("held for %v", d)
	}
}

// A config file that is a symbolic link stays one: the file it names gets
// the change. Temporary files from a crash are cleared at start.
func TestSettingsSymlinkAndLeftovers(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "real"), filepath.Join(dir, "config")
	must(t, os.WriteFile(target, []byte("ADB=off\n"), 0o600))
	must(t, os.Symlink(target, link))
	must(t, os.WriteFile(filepath.Join(dir, ".config-123"), []byte("half"), 0o600))
	set := newSettingsSource(link, "auto", "off", func() {})
	if _, err := os.Stat(filepath.Join(dir, ".config-123")); err == nil {
		t.Fatal("leftover temporary file kept")
	}
	must(t, writeFileAtomic(set.path, []byte(rewriteConfig("ADB=off\n", setting{"GADGET", "uac2"}, setting{"ADB", "keep"}))))
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the link was replaced by a file")
	}
	if text, _ := os.ReadFile(target); string(text) != "ADB=keep\nGADGET=uac2\n" {
		t.Fatalf("target holds %q", text)
	}
}

// Without -config there is no settings endpoint, at the level of run.
func TestRunWithoutConfigHasNoSettings(t *testing.T) {
	quietLog(t)
	p := newFakePhone(t, "uac2")
	base, stop := startRun(t, defaults(), p.env)
	defer stop()
	res, err := http.Get(base + "/v1/settings")
	must(t, err)
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /v1/settings without -config: %d", res.StatusCode)
	}
}

// The phone's facts in the report: a read that got no properties is not
// kept, and the next report reads again. At boot the first read came at the
// same moment as the gadget manager's getprop, and only one runs at a time,
// so it got nothing (0.4.2 to 0.5.0 then said "Phone: unknown" for good);
// the read at start now tries again until getprop answers.
func TestReportRetriesPhoneFacts(t *testing.T) {
	props := map[string]string{"ro.product.manufacturer": "Xiaomi", "ro.product.model": "Redmi Note 10 Pro", "ro.build.version.release": "12",
		"ro.build.version.sdk": "32"}
	var calls atomic.Int32
	answer := atomic.Bool{}
	env := gadgetEnv{props: func() map[string]string {
		calls.Add(1)
		if !answer.Load() {
			return nil
		}
		return props
	}, osRelease: filepath.Join(t.TempDir(), "osrelease"), unsupported: errors.New("no gadget here")}
	must(t, os.WriteFile(env.osRelease, []byte("4.14.284-VantomKernel\n"), 0o600))
	rep := &reportSource{env: env, asound: t.TempDir()}
	st := &statusSource{started: time.Now(), ring: newRing(1920), rate: 48000, pick: newCardPicker()}
	first := string(rep.text(st, time.Now()))
	answer.Store(true)
	second := string(rep.text(st, time.Now()))
	third := string(rep.text(st, time.Now()))
	if !strings.Contains(first, "Phone: unknown") || !strings.Contains(first, "Kernel: 4.14.284-VantomKernel") ||
		!strings.Contains(second, "Phone: Xiaomi Redmi Note 10 Pro\nSystem: Android 12 (SDK 32)") || second != third || calls.Load() != 2 {
		t.Fatalf("%d reads of the properties; reports:\n%s\n---\n%s", calls.Load(), first, second)
	}
	if zone := time.Now().Format("MST"); !strings.Contains(second, "Log, last 0 lines (times in "+zone+"):") {
		t.Fatalf("the log's time zone is not named:\n%s", second)
	}

	// The boot: getprop is one at a time, and the gadget manager's first
	// read is out when the report's starts. The report's read waits for it
	// and shares its answer.
	var inner atomic.Int32
	slow := func() map[string]string { inner.Add(1); time.Sleep(200 * time.Millisecond); return props }
	env.props = boundedProps(slow, time.Second)
	go env.props() // the gadget manager's first read
	time.Sleep(20 * time.Millisecond)
	rep = &reportSource{env: env, asound: t.TempDir()}
	if p, ok := rep.learn(); !ok || p.model != "Xiaomi Redmi Note 10 Pro" || inner.Load() != 1 {
		t.Fatalf("the read at the same moment as another: %+v, %d getprop runs", p, inner.Load())
	}

	// A read at start that gets nothing (getprop past its deadline) is tried
	// again.
	saved := learnRetry
	learnRetry = 50 * time.Millisecond
	t.Cleanup(func() { learnRetry = saved })
	answer.Store(false)
	env.props = func() map[string]string {
		if calls.Add(1) > 4 {
			return props
		}
		return nil
	}
	rep = &reportSource{env: env, asound: t.TempDir()}
	rep.learnAtStart(t.Context())
	if p := rep.phone.Load(); p == nil || p.model != "Xiaomi Redmi Note 10 Pro" {
		t.Fatalf("phone facts after the read at start: %+v", p)
	}
}

// The boot as the daemon runs it: the gadget manager and the report read
// the properties at once from a getprop that takes 150 ms; the report shows
// the phone.
func TestReportAtBootShowsPhone(t *testing.T) {
	quietLog(t)
	fastGadgets(t)
	ph := newFakePhone(t)
	ph.props["ro.product.manufacturer"] = "Xiaomi"
	ph.props["ro.product.model"] = "Mi 9T"
	ph.props["ro.build.version.release"] = "11"
	ph.props["ro.build.version.sdk"] = "30"
	inner := ph.env.props
	ph.env.props = func() map[string]string { time.Sleep(150 * time.Millisecond); return inner() }
	c := defaults()
	c.kind, c.gadget = "tone", "auto"
	c.configFile = filepath.Join(t.TempDir(), "config")
	l, err := listen("127.0.0.1:0")
	must(t, err)
	c.addr = l.Addr().String()
	l.Close()
	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() { errc <- run(ctx, c, ph.env) }()
	defer func() {
		cancel()
		<-errc
	}()
	until(t, 5*time.Second, "the daemon answers", func() bool {
		r, err := http.Get("http://" + c.addr + "/v1/status")
		if err == nil {
			r.Body.Close()
		}
		return err == nil
	})
	time.Sleep(time.Second)
	r, err := http.Get("http://" + c.addr + "/v1/report")
	must(t, err)
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !strings.Contains(string(b), "Phone: Xiaomi Mi 9T\nSystem: Android 11 (SDK 30)") {
		t.Fatalf("report after start:\n%s", b)
	}
}
