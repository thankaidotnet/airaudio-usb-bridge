package main

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakeConfigFS stands in for configfs on a temporary tree: mkdir succeeds
// only for function types the fake kernel offers, rmdir removes a function
// with its attributes, the UDC file binds and unbinds. It records every change.
type fakeConfigFS struct {
	mu        sync.Mutex
	base      string
	functions map[string]bool
	ops       []string
	failBinds int          // binds still to refuse
	delay     atomic.Int64 // nanoseconds each change takes, to make a restore slow
	hold      atomic.Pointer[chan struct{}]
}

// wait blocks every operation, reads included, while a hold is set: a
// kernel interface that stopped answering.
func (f *fakeConfigFS) wait() {
	if c := f.hold.Load(); c != nil {
		<-*c
	}
}

func (f *fakeConfigFS) record(op string) {
	f.wait()
	time.Sleep(time.Duration(f.delay.Load()))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, op)
}

func (f *fakeConfigFS) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ops := f.ops
	f.ops = nil
	return ops
}

func (f *fakeConfigFS) short(p string) string {
	rel, err := filepath.Rel(f.base, p)
	if err != nil {
		return p
	}
	return rel
}

func (f *fakeConfigFS) Mkdir(p string) error {
	if filepath.Base(filepath.Dir(p)) == "functions" {
		kind, _, _ := strings.Cut(filepath.Base(p), ".")
		if !f.functions[kind] {
			return &fs.PathError{Op: "mkdir", Path: p, Err: syscall.ENOENT}
		}
	}
	if err := os.Mkdir(p, 0o755); err != nil {
		return err
	}
	f.record("mkdir " + f.short(p))
	return nil
}

func (f *fakeConfigFS) Rmdir(p string) error {
	f.record("rmdir " + f.short(p))
	return os.RemoveAll(p)
}

func (f *fakeConfigFS) Symlink(target, link string) error {
	f.record("link " + f.short(link) + " " + f.short(target))
	return os.Symlink(target, link)
}

func (f *fakeConfigFS) Remove(p string) error {
	f.record("rm " + f.short(p))
	return os.Remove(p)
}

func (f *fakeConfigFS) Write(p, value string) error {
	stored := value
	if filepath.Base(p) == "UDC" {
		current, _ := readAttr(p)
		switch {
		case value == "none":
			stored = ""
		case current != "":
			return &fs.PathError{Op: "write", Path: p, Err: syscall.EBUSY}
		case f.failBinds > 0:
			f.failBinds--
			return &fs.PathError{Op: "write", Path: p, Err: syscall.ENODEV}
		}
	}
	f.record(f.short(p) + "=" + value)
	return os.WriteFile(p, []byte(stored+"\n"), 0o644)
}

func (f *fakeConfigFS) Read(p string) (string, error) {
	f.wait()
	return readAttr(p)
}

func (f *fakeConfigFS) ReadDir(p string) ([]os.DirEntry, error) {
	f.wait()
	return os.ReadDir(p)
}

func (f *fakeConfigFS) Readlink(p string) (string, error) {
	f.wait()
	return os.Readlink(p)
}
func (f *fakeConfigFS) Exists(p string) bool {
	f.wait()
	_, err := os.Lstat(p)
	return err == nil
}

type fakePhone struct {
	root, gadget, config, udc string
	fs                        *fakeConfigFS
	props                     map[string]string
	env                       gadgetEnv
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// newFakePhone builds the test phone as Android leaves it with USB
// debugging on: adb alone, Google's ids, the controller bound and a host
// attached. functions lists the audio function types the kernel offers.
func newFakePhone(t *testing.T, functions ...string) *fakePhone {
	root := t.TempDir()
	p := &fakePhone{root: root, gadget: filepath.Join(root, "config/usb_gadget/g1"), udc: filepath.Join(root, "sys/class/udc")}
	p.config = filepath.Join(p.gadget, "configs/b.1")
	for _, dir := range []string{"functions/ffs.adb", "functions/mtp.gs0", "configs/b.1/strings/0x409"} {
		must(t, os.MkdirAll(filepath.Join(p.gadget, dir), 0o755))
	}
	must(t, os.MkdirAll(filepath.Join(p.udc, "a600000.dwc3"), 0o755))
	for name, value := range map[string]string{
		"UDC": "a600000.dwc3", "idVendor": "0x18d1", "idProduct": "0x4ee7", "bDeviceClass": "0x00",
		"bDeviceSubClass": "0x00", "bDeviceProtocol": "0x00", "configs/b.1/strings/0x409/configuration": "adb",
	} {
		must(t, os.WriteFile(filepath.Join(p.gadget, name), []byte(value+"\n"), 0o644))
	}
	p.setHost("configured")
	must(t, os.Symlink(filepath.Join(p.gadget, "functions/ffs.adb"), filepath.Join(p.config, "f1")))
	p.fs = &fakeConfigFS{base: p.gadget, functions: map[string]bool{}}
	for _, f := range functions {
		p.fs.functions[f] = true
	}
	p.props = map[string]string{"sys.usb.controller": "a600000.dwc3", "persist.sys.usb.config": "adb", "sys.usb.ffs.ready": "1"}
	p.env = gadgetEnv{
		configRoots: []string{filepath.Join(root, "missing"), filepath.Join(root, "config/usb_gadget")},
		udcDir:      p.udc, modulesDir: filepath.Join(root, "sys/module"), osRelease: filepath.Join(root, "osrelease"),
		fs: p.fs, props: func() map[string]string { return p.props }, root: true,
	}
	return p
}

func (p *fakePhone) function(name string) string { return filepath.Join(p.gadget, "functions", name) }

func (p *fakePhone) setHost(state string) {
	os.WriteFile(filepath.Join(p.udc, "a600000.dwc3", "state"), []byte(state+"\n"), 0o644)
}

// state reads what a host would see: links, ids, class, configuration
// string, binding and the function directories.
func (p *fakePhone) state(t *testing.T) map[string]string {
	t.Helper()
	s := map[string]string{}
	for _, name := range []string{"UDC", "idVendor", "idProduct", "bDeviceClass", "bDeviceSubClass", "bDeviceProtocol", "configs/b.1/strings/0x409/configuration"} {
		v, err := readAttr(filepath.Join(p.gadget, name))
		must(t, err)
		s[name] = v
	}
	entries, err := os.ReadDir(p.config)
	must(t, err)
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(filepath.Join(p.config, e.Name()))
			must(t, err)
			s["link "+e.Name()] = filepath.Base(target)
		}
	}
	functions, err := os.ReadDir(filepath.Join(p.gadget, "functions"))
	must(t, err)
	for _, f := range functions {
		s["function "+f.Name()] = "dir"
	}
	return s
}

// applied is what the manager says it has in place.
func applied(s *gadgetState) string {
	if s.applied {
		return s.function
	}
	return "none"
}

func (p *fakePhone) manager(requested, adb string) *gadgetManager {
	return newGadgetManager(p.env, requested, adb, 48000)
}

// The steps of up() in tools/gadget_audio.sh, in its order and with its
// values, except req_number: the script's REQS default is 16, the daemon's 64.
func scriptSteps(fn string, adb bool) []string {
	steps := []string{"UDC=none", "rm configs/b.1/f1", "mkdir functions/" + fn + ".pcm",
		"functions/" + fn + ".pcm/c_chmask=3", "functions/" + fn + ".pcm/c_srate=48000",
		"functions/" + fn + ".pcm/c_ssize=2", "functions/" + fn + ".pcm/req_number=64"}
	if fn == "uac2" {
		steps = append(steps, "functions/uac2.pcm/p_chmask=3", "functions/uac2.pcm/p_srate=48000", "functions/uac2.pcm/p_ssize=2",
			"bDeviceClass=0xEF", "bDeviceSubClass=0x02", "bDeviceProtocol=0x01")
	} else {
		steps = append(steps, "bDeviceClass=0x00", "bDeviceSubClass=0x00", "bDeviceProtocol=0x00")
	}
	steps = append(steps, "idVendor=0x1d6b", "link configs/b.1/f1 functions/"+fn+".pcm")
	switch {
	case !adb:
		steps = append(steps, "idProduct=0x0101", "configs/b.1/strings/0x409/configuration="+fn)
	case fn == "uac2":
		steps = append(steps, "link configs/b.1/f2 functions/ffs.adb", "idProduct=0x0104", "configs/b.1/strings/0x409/configuration=uac2+adb")
	default:
		steps = append(steps, "link configs/b.1/f2 functions/ffs.adb", "idProduct=0x0105", "configs/b.1/strings/0x409/configuration=uac1spk+adb")
	}
	return append(steps, "UDC=a600000.dwc3")
}

// untilApplied runs checks 2 s apart after from until the manager applies, and
// returns that time.
func untilApplied(t *testing.T, g *gadgetManager, from time.Time) time.Time {
	t.Helper()
	if at, ok := ticks(g, from, 60); ok {
		return at
	}
	t.Fatal("never applied")
	return time.Time{}
}

// ticks runs n checks 2 s apart after from and returns the first that applied.
func ticks(g *gadgetManager, from time.Time, n int) (time.Time, bool) {
	for i := 1; i <= n; i++ {
		if now := from.Add(time.Duration(2*i) * time.Second); g.tick(now) {
			return now, true
		}
	}
	return time.Time{}, false
}

// fast shortens the manager's waits for tests that run it in real time.
func fast(g *gadgetManager) {
	g.interval, g.quiet, g.minGap, g.staleAfter = 10*time.Millisecond, 30*time.Millisecond, 50*time.Millisecond, time.Second
}

func TestGadgetSetupOrder(t *testing.T) {
	for _, fn := range []string{"uac1spk", "uac2"} {
		for _, adb := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s adb=%t", fn, adb), func(t *testing.T) {
				p := newFakePhone(t, fn)
				g := p.manager(fn, map[bool]string{true: "keep", false: "off"}[adb])
				if !g.setup() {
					t.Fatal("setup")
				}
				if ops := p.fs.take(); len(ops) != 0 {
					t.Fatalf("setup changed USB: %v", ops)
				}
				untilApplied(t, g, time.Now())
				want := []string{"mkdir functions/" + fn + ".probe", "rmdir functions/" + fn + ".probe"}
				want = append(want, scriptSteps(fn, adb)...)
				if got := p.fs.take(); !slices.Equal(got, want) {
					t.Fatalf("steps:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
				s := g.state.Load()
				if applied(s) != fn || s.adb != adb || s.problem != nil || s.controller != "a600000.dwc3" || s.reapplies != 0 {
					t.Fatalf("published %+v", s)
				}
			})
		}
	}
}

func TestGadgetAutoFallsBack(t *testing.T) {
	p := newFakePhone(t, "uac2")
	g := p.manager("auto", "off")
	g.setup()
	untilApplied(t, g, time.Now())
	ops := p.fs.take()
	if !slices.Equal(ops[:2], []string{"mkdir functions/uac2.probe", "rmdir functions/uac2.probe"}) || !slices.Equal(ops[2:], scriptSteps("uac2", false)) {
		t.Fatalf("auto without uac1spk:\n%s", strings.Join(ops, "\n"))
	}
	if s := g.state.Load(); applied(s) != "uac2" || *s.uac2 != true || *s.uac1spk != false {
		t.Fatalf("published %+v", s)
	}

	p = newFakePhone(t, "uac1spk", "uac2")
	g = p.manager("auto", "off")
	g.setup()
	untilApplied(t, g, time.Now())
	if s := g.state.Load(); applied(s) != "uac1spk" {
		t.Fatalf("auto with both chose %q", applied(s))
	}

	// Neither: nothing is unbound or changed, and the daemon keeps going.
	p = newFakePhone(t)
	before := p.state(t)
	g = p.manager("auto", "auto")
	g.setup()
	if _, ok := ticks(g, time.Now(), 30); ok {
		t.Fatal("applied with no audio function")
	}
	if ops := p.fs.take(); len(ops) != 0 {
		t.Fatalf("changed the gadget with no audio function: %v", ops)
	}
	if !maps.Equal(p.state(t), before) {
		t.Fatal("gadget changed")
	}
	if s := g.state.Load(); applied(s) != "none" || s.problem != errNoFunction {
		t.Fatalf("published %+v", s)
	}
	g.restore()
	if ops := p.fs.take(); len(ops) != 0 {
		t.Fatalf("restore after nothing applied: %v", ops)
	}

	// An explicit function that the kernel lacks is not fatal either.
	p = newFakePhone(t, "uac2")
	g = p.manager("uac1spk", "auto")
	g.setup()
	ticks(g, time.Now(), 30)
	if s := g.state.Load(); applied(s) != "none" || s.problem == nil || !maps.Equal(p.state(t), before) {
		t.Fatalf("published %+v", s)
	}
}

func TestGadgetADBDecision(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		props map[string]string
		want  bool
	}{
		{"auto", map[string]string{"persist.sys.usb.config": "adb", "sys.usb.ffs.ready": "1"}, true},
		{"auto", map[string]string{"persist.sys.usb.config": "mtp,adb", "sys.usb.ffs.ready": "1"}, true},
		{"auto", map[string]string{"persist.sys.usb.config": "", "sys.usb.config": "adb", "sys.usb.state": "adb", "sys.usb.ffs.ready": "1"}, true},
		{"auto", map[string]string{"persist.sys.usb.config": "mtp", "sys.usb.ffs.ready": "1"}, false},
		{"auto", map[string]string{"persist.sys.usb.config": "adb", "sys.usb.ffs.ready": "0"}, false},
		{"auto", map[string]string{"persist.sys.usb.config": "adbd"}, false},
		{"auto", nil, true}, // no properties: follow Android's link to ffs.adb
		{"keep", map[string]string{}, true},
		{"off", map[string]string{"persist.sys.usb.config": "adb", "sys.usb.ffs.ready": "1"}, false},
	} {
		p := newFakePhone(t, "uac2")
		p.props = tc.props
		if tc.props != nil {
			tc.props["sys.usb.controller"] = "a600000.dwc3"
		}
		g := p.manager("uac2", tc.mode)
		g.setup()
		untilApplied(t, g, time.Now())
		if s := g.state.Load(); s.adb != tc.want || applied(s) != "uac2" {
			t.Errorf("%s %v: adb=%t want %t", tc.mode, tc.props, s.adb, tc.want)
		}
	}
	// Without an ffs.adb function there is nothing to keep.
	p := newFakePhone(t, "uac2")
	must(t, os.Remove(filepath.Join(p.config, "f1")))
	must(t, os.Remove(filepath.Join(p.gadget, "functions/ffs.adb")))
	g := p.manager("uac2", "keep")
	g.setup()
	untilApplied(t, g, time.Now())
	if s := g.state.Load(); s.adb {
		t.Fatal("kept a missing adb function")
	}
}

func TestGadgetRestoresOnStop(t *testing.T) {
	for _, fn := range []string{"uac1spk", "uac2"} {
		p := newFakePhone(t, fn)
		before := p.state(t)
		g := p.manager("auto", "keep")
		fast(g)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go g.run(ctx, done)
		deadline := time.Now().Add(5 * time.Second)
		for applied(g.state.Load()) != fn {
			if time.Now().After(deadline) {
				t.Fatal("not set up")
			}
			time.Sleep(time.Millisecond)
		}
		if s := p.state(t); s["link f1"] != fn+".pcm" || s["link f2"] != "ffs.adb" || s["UDC"] != "a600000.dwc3" {
			t.Fatalf("set up: %v", s)
		}
		cancel()
		<-done
		if after := p.state(t); !maps.Equal(after, before) {
			t.Fatalf("after stop:\n%v\nwant:\n%v", after, before)
		}
		if s := g.state.Load(); applied(s) != "none" {
			t.Fatalf("published %+v after stop", s)
		}
	}
}

// android rewrites the gadget the way init does it: plain adb, or file
// transfer next to adb.
func (p *fakePhone) android(t *testing.T, mode string) {
	t.Helper()
	f, link := p.fs, func(name string) string { return filepath.Join(p.config, name) }
	must(t, f.Write(filepath.Join(p.gadget, "UDC"), "none"))
	for _, name := range []string{"f1", "f2", "f3"} {
		if f.Exists(link(name)) {
			must(t, f.Remove(link(name)))
		}
	}
	if mode == "mtp" {
		must(t, f.Write(filepath.Join(p.gadget, "idProduct"), "0xff48"))
		must(t, f.Write(link("strings/0x409/configuration"), "mtp_adb"))
		must(t, f.Symlink(filepath.Join(p.gadget, "functions/mtp.gs0"), link("f1")))
		must(t, f.Symlink(filepath.Join(p.gadget, "functions/ffs.adb"), link("f2")))
	} else {
		must(t, f.Write(filepath.Join(p.gadget, "idProduct"), "0x4ee7"))
		must(t, f.Write(link("strings/0x409/configuration"), "adb"))
		must(t, f.Symlink(filepath.Join(p.gadget, "functions/ffs.adb"), link("f1")))
	}
	must(t, f.Write(filepath.Join(p.gadget, "UDC"), "a600000.dwc3"))
}

// A cable event makes Android put back its plain adb setup: the speaker
// comes back once that setup has been quiet for 6 s.
func TestGadgetReappliesAfterAndroidRewrite(t *testing.T) {
	p := newFakePhone(t, "uac2")
	g := p.manager("auto", "auto")
	g.setup()
	start := untilApplied(t, g, time.Now())
	p.fs.take()
	if _, ok := ticks(g, start, 5); ok {
		t.Fatal("re-applied while intact")
	}
	at := start.Add(10 * time.Second)
	p.android(t, "adb")
	plain := p.state(t)
	delete(plain, "function uac2.pcm") // Android unlinks it; a stop removes it
	plain["bDeviceClass"], plain["bDeviceSubClass"], plain["bDeviceProtocol"], plain["idVendor"] = "0xEF", "0x02", "0x01", "0x1d6b"
	p.fs.take()
	// Seen at +2, +4, +6, +8: applied at +8, 6 s after it was first seen.
	if when, ok := ticks(g, at, 10); !ok || when != at.Add(8*time.Second) {
		t.Fatalf("re-applied at %v, want %v", when.Sub(at), 8*time.Second)
	}
	ops := p.fs.take()
	if !slices.Contains(ops, "link configs/b.1/f1 functions/uac2.pcm") || !slices.Contains(ops, "rm configs/b.1/f1") {
		t.Fatalf("re-apply steps: %v", ops)
	}
	if s := g.state.Load(); s.reapplies != 1 || applied(s) != "uac2" || !s.adb || s.other != "" {
		t.Fatalf("published %+v", s)
	}

	// Undone again within the minute: the gap doubles to 10 s, so the
	// quiet 6 s are not enough on their own.
	at = at.Add(8 * time.Second)
	p.android(t, "adb")
	if when, ok := ticks(g, at.Add(-2*time.Second), 10); !ok || when.Sub(at) != 10*time.Second {
		t.Fatalf("second re-apply %v after the first, want 10s", when.Sub(at))
	}

	// A stop puts back Android's latest setup, not the one from start.
	g.restore()
	if after := p.state(t); !maps.Equal(after, plain) {
		t.Fatalf("after stop:\n%v\nwant:\n%v", after, plain)
	}
}

// The state from the phone trial: file transfer chosen with adb on, our
// function directory still there, the controller bound and configured.
// The manager stands back, says so, and returns when USB is plain again.
func TestGadgetStandsBackForAnotherMode(t *testing.T) {
	p := newFakePhone(t, "uac1spk")
	g := p.manager("auto", "auto")
	g.setup()
	start := untilApplied(t, g, time.Now())
	p.android(t, "mtp")
	mtp := p.state(t)
	if mtp["function uac1spk.pcm"] != "dir" || mtp["link f1"] != "mtp.gs0" || mtp["link f2"] != "ffs.adb" || mtp["UDC"] != "a600000.dwc3" {
		t.Fatalf("not the trial state: %v", mtp)
	}
	p.fs.take()
	if _, ok := ticks(g, start, 60); ok {
		t.Fatal("re-applied over file transfer")
	}
	if ops := p.fs.take(); len(ops) != 0 {
		t.Fatalf("touched USB while file transfer was set: %v", ops)
	}
	if s := g.state.Load(); s.other != "mtp.gs0" || s.applied || s.reapplies != 0 {
		t.Fatalf("published %+v", s)
	}
	// A stop now leaves Android's setup as it is.
	g.restore()
	if after := p.state(t); !maps.Equal(after, mtp) {
		t.Fatalf("a stop changed Android's file transfer setup: %v", after)
	}

	// Back to "No data transfer": the speaker returns once that is quiet.
	p.android(t, "adb")
	at := start.Add(2 * time.Minute)
	if when, ok := ticks(g, at, 10); !ok || when != at.Add(8*time.Second) {
		t.Fatalf("speaker back after %v, want 8s", when.Sub(at))
	}
	if s := g.state.Load(); s.other != "" || applied(s) != "uac1spk" || s.reapplies != 1 {
		t.Fatalf("published %+v", s)
	}

	// Already in another mode when the daemon starts: nothing is touched,
	// not even a probe, and the capabilities stay unknown.
	p = newFakePhone(t, "uac2")
	p.android(t, "mtp")
	before := p.state(t)
	p.fs.take()
	g = p.manager("auto", "auto")
	g.setup()
	ticks(g, time.Now(), 60)
	if ops := p.fs.take(); len(ops) != 0 {
		t.Fatalf("touched USB over file transfer: %v", ops)
	}
	if s := g.state.Load(); s.other != "mtp.gs0" || s.applied || s.uac1spk != nil || s.uac2 != nil || !maps.Equal(p.state(t), before) {
		t.Fatalf("published %+v", s)
	}
}

// Every function that is not adb or ours is another USB mode.
func TestGadgetStandsBackForEveryForeignFunction(t *testing.T) {
	for _, function := range []string{"mtp.gs0", "ffs.mtp", "ptp.gs1", "rndis.rndis", "gsi.rndis", "ncm.0", "midi.gs5",
		"accessory.gs2", "audio_source.gs3", "mass_storage.0", "diag.diag", "something.new"} {
		p := newFakePhone(t, "uac2")
		must(t, os.MkdirAll(filepath.Join(p.gadget, "functions", function), 0o755))
		must(t, os.Symlink(filepath.Join(p.gadget, "functions", function), filepath.Join(p.config, "f2")))
		g := p.manager("auto", "auto")
		g.setup()
		if _, ok := ticks(g, time.Now(), 30); ok || len(p.fs.take()) != 0 || g.state.Load().other != function {
			t.Errorf("%s: did not stand back (%+v)", function, g.state.Load())
		}
		if otherMode([]savedLink{{"f1", "ffs.adb"}, {"f2", "uac2.pcm"}, {"f3", "uac1spk.pcm"}}) != "" {
			t.Fatal("adb or ours counted as another mode")
		}
	}
}

func TestGadgetFailedBindPutsBackAndRetries(t *testing.T) {
	p := newFakePhone(t, "uac2")
	before := p.state(t)
	p.fs.failBinds = 1
	g := p.manager("uac2", "keep")
	g.setup()
	start := untilApplied(t, g, time.Now())
	if s := g.state.Load(); applied(s) != "none" || s.problem == nil || s.failures != 1 || s.reapplies != 0 {
		t.Fatalf("published %+v", s)
	}
	if after := p.state(t); !maps.Equal(after, before) {
		t.Fatalf("after failed bind:\n%v\nwant:\n%v", after, before)
	}
	// The retry waits for a new quiet stretch (6 s) and the doubled gap (10 s).
	if when, ok := ticks(g, start, 10); !ok || when.Sub(start) != 10*time.Second {
		t.Fatalf("retried after %v, want 10s", when.Sub(start))
	}
	// Our own retry is not a re-apply.
	if s := g.state.Load(); applied(s) != "uac2" || s.problem != nil || s.failures != 1 || s.reapplies != 0 {
		t.Fatalf("published %+v", s)
	}
}

// The port must be plain and unchanged for 6 s (at least three checks)
// before an apply; any change starts the count again.
func TestGadgetWaitsForQuietPort(t *testing.T) {
	p := newFakePhone(t, "uac2")
	g := p.manager("uac2", "off")
	g.setup()
	start := untilApplied(t, g, time.Now())
	f1 := filepath.Join(p.config, "f1")

	// The checker's case: no links and no binding, seen at two checks long
	// after the last attempt, is not enough.
	must(t, p.fs.Write(filepath.Join(p.gadget, "UDC"), "none"))
	must(t, os.Remove(f1))
	at := start.Add(time.Minute)
	if g.tick(at) || g.tick(at.Add(2*time.Second)) || g.tick(at.Add(4*time.Second)) {
		t.Fatal("applied before 6 s of quiet")
	}
	// A change at +5 s (adb linked) starts the count again.
	must(t, os.Symlink(filepath.Join(p.gadget, "functions/ffs.adb"), f1))
	for _, d := range []time.Duration{6, 8, 10} {
		if g.tick(at.Add(d * time.Second)) {
			t.Fatalf("applied %v after the start of the stretch at +6s", d-6)
		}
	}
	if !g.tick(at.Add(12 * time.Second)) {
		t.Fatal("no apply after 6 s of the same plain state")
	}

	// Never at fewer than three checks, however far apart.
	p.android(t, "adb")
	at = at.Add(time.Hour)
	if g.tick(at) || g.tick(at.Add(time.Minute)) || !g.tick(at.Add(2*time.Minute)) {
		t.Fatal("three checks rule")
	}
}

// Android's own properties only ever make the manager wait.
func TestGadgetWaitsWhileAndroidIsBusy(t *testing.T) {
	p := newFakePhone(t, "uac2")
	g := p.manager("uac2", "auto")
	g.setup()
	start := untilApplied(t, g, time.Now())

	// Half-way to file transfer: links gone, adb alone or nothing, while
	// sys.usb.config already asks for mtp. No apply; then Android links mtp
	// and the manager stands back.
	p.props["sys.usb.config"], p.props["sys.usb.state"] = "mtp,adb", "adb"
	p.android(t, "adb")
	at := start.Add(time.Minute)
	if _, ok := ticks(g, at, 8); ok {
		t.Fatal("applied while sys.usb.config asked for mtp")
	}
	p.android(t, "mtp")
	p.props["sys.usb.state"] = "mtp,adb"
	if _, ok := ticks(g, at.Add(16*time.Second), 30); ok || g.state.Load().other != "mtp.gs0" {
		t.Fatal("did not stand back")
	}

	// Back to plain with both properties at "adb": applied after 6 s.
	p.props["sys.usb.config"], p.props["sys.usb.state"] = "adb", "adb"
	p.android(t, "adb")
	at = at.Add(10 * time.Minute)
	if when, ok := ticks(g, at, 10); !ok || when.Sub(at) != 8*time.Second {
		t.Fatalf("applied after %v, want 8s", when.Sub(at))
	}

	// The asked and applied values differ (init still working): wait.
	p.android(t, "adb")
	p.props["sys.usb.config"], p.props["sys.usb.state"] = "adb", "none"
	at = at.Add(10 * time.Minute)
	if _, ok := ticks(g, at, 8); ok {
		t.Fatal("applied while sys.usb.config and sys.usb.state differ")
	}
	// Init finishes: applied at the next check.
	p.props["sys.usb.state"] = "adb"
	if !g.tick(at.Add(18 * time.Second)) {
		t.Fatal("no apply once Android was done")
	}

	// Stale values that never change (a gadget HAL phone at boot): read
	// unchanged for 20 s while the links stay plain and quiet, they are
	// ignored, and from then on, until they change, they cause no wait.
	// First read at +8 (after 6 s of quiet), stale at +28.
	p.props["sys.usb.config"], p.props["sys.usb.state"] = "mtp,adb", "mtp,adb"
	p.android(t, "adb")
	at = at.Add(10 * time.Minute)
	when, ok := ticks(g, at, 30)
	if !ok || when.Sub(at) != 28*time.Second {
		t.Fatalf("applied after %v with stale properties, want 28s", when.Sub(at))
	}
	p.android(t, "adb")
	at = at.Add(10 * time.Minute)
	if when, ok := ticks(g, at, 30); !ok || when.Sub(at) != 8*time.Second {
		t.Fatalf("applied after %v with known stale properties, want 8s", when.Sub(at))
	}
	// Changed values count again.
	p.props["sys.usb.config"] = "rndis,adb"
	p.android(t, "adb")
	at = at.Add(10 * time.Minute)
	if when, ok := ticks(g, at, 30); !ok || when.Sub(at) < 22*time.Second {
		t.Fatalf("applied after %v with fresh busy properties", when.Sub(at))
	}
	// Without properties there is nothing to wait for.
	p.props = nil
	p.android(t, "adb")
	at = at.Add(10 * time.Minute)
	if when, ok := ticks(g, at, 30); !ok || when.Sub(at) != 8*time.Second {
		t.Fatalf("applied after %v without properties, want 8s", when.Sub(at))
	}
}

// adb that was not ready at the apply comes back once it is, so a user
// with adb over USB only is not locked out.
func TestGadgetADBComesBackWhenReady(t *testing.T) {
	p := newFakePhone(t, "uac2")
	p.props["sys.usb.ffs.ready"] = "0"
	g := p.manager("uac2", "auto")
	g.setup()
	start := untilApplied(t, g, time.Now())
	if s := g.state.Load(); s.adb || p.state(t)["link f2"] != "" {
		t.Fatalf("adb linked before it was ready: %+v", s)
	}
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	for i := 2; i <= 60; i += 2 {
		if g.tick(at(i)) {
			t.Fatalf("re-applied at %d s while adb was not ready", i)
		}
	}
	p.props["sys.usb.ffs.ready"] = "1"
	applied := 0
	for i := 62; i <= 90 && applied == 0; i += 2 {
		if g.tick(at(i)) {
			applied = i
		}
	}
	// Properties are read every 10 s; the port has long been quiet.
	if applied == 0 || applied > 72 {
		t.Fatalf("adb came back at %d s", applied)
	}
	if s := g.state.Load(); !s.adb || s.reapplies != 1 || p.state(t)["link f2"] != "ffs.adb" {
		t.Fatalf("published %+v, links %v", s, p.state(t))
	}

	// The reverse: debugging switched off while adb is linked and the setup
	// intact is left alone; adbd stopping unbinds the gadget, which is
	// caught as a changed setup.
	p.props["persist.sys.usb.config"], p.props["sys.usb.ffs.ready"] = "", "0"
	for i := applied + 2; i <= applied+120; i += 2 {
		if g.tick(at(i)) {
			t.Fatalf("re-applied at %d s with adb linked and the setup intact", i)
		}
	}

	// With -gadget-adb off, adb never comes back.
	p = newFakePhone(t, "uac2")
	g = p.manager("uac2", "off")
	g.setup()
	start = untilApplied(t, g, time.Now())
	for i := 2; i <= 60; i += 2 {
		if g.tick(at(i)) {
			t.Fatal("re-applied with -gadget-adb off")
		}
	}
}

// What a stop puts back when the recorded setup has no links: plain adb if
// adb is ready, and the controller bound whenever there are links.
func TestGadgetHalfRewrittenSnapshot(t *testing.T) {
	// The snapshot is taken at the apply, which now waits for 6 s of quiet;
	// a half-rewritten state that stays that long is what gets recorded.
	setUp := func(t *testing.T, debugging bool, change func(p *fakePhone)) *fakePhone {
		p := newFakePhone(t, "uac2")
		if !debugging {
			p.props["persist.sys.usb.config"], p.props["sys.usb.ffs.ready"] = "", "0"
		}
		g := p.manager("uac2", "auto")
		g.setup()
		start := untilApplied(t, g, time.Now())
		change(p)
		if when, ok := ticks(g, start.Add(time.Minute), 10); !ok || when.Sub(start.Add(time.Minute)) != 8*time.Second {
			t.Fatalf("re-applied after %v, want 8s", when.Sub(start.Add(time.Minute)))
		}
		g.restore()
		return p
	}
	unlinked := func(p *fakePhone) {
		must(t, p.fs.Write(filepath.Join(p.gadget, "UDC"), "none"))
		for _, name := range []string{"f1", "f2"} {
			if p.fs.Exists(filepath.Join(p.config, name)) {
				must(t, p.fs.Remove(filepath.Join(p.config, name)))
			}
		}
	}
	s := setUp(t, true, unlinked).state(t)
	if s["UDC"] != "a600000.dwc3" || s["link f1"] != "ffs.adb" || s["link f2"] != "" || s["idVendor"] != "0x18d1" ||
		s["idProduct"] != "0x4ee7" || s["configs/b.1/strings/0x409/configuration"] != "adb" || s["bDeviceClass"] != "0x00" {
		t.Fatalf("after a stop from a half-rewritten setup: %v", s)
	}
	// Without adb ready nothing would bind: the controller stays unbound
	// until Android sets USB up again.
	s = setUp(t, false, unlinked).state(t)
	if s["UDC"] != "" || s["link f1"] != "" || s["function uac2.pcm"] != "" {
		t.Fatalf("after a stop without adb: %v", s)
	}
	// Links added but not bound yet: the stop binds them.
	s = setUp(t, true, func(p *fakePhone) {
		unlinked(p)
		must(t, p.fs.Symlink(filepath.Join(p.gadget, "functions/ffs.adb"), filepath.Join(p.config, "f1")))
	}).state(t)
	if s["UDC"] != "a600000.dwc3" || s["link f1"] != "ffs.adb" {
		t.Fatalf("after a stop from links without a binding: %v", s)
	}
}

func TestGadgetLeftoverFromCrash(t *testing.T) {
	p := newFakePhone(t, "uac2")
	g := p.manager("uac2", "off")
	g.setup() // a run that is then killed: nothing is put back
	untilApplied(t, g, time.Now())
	p.fs.take()
	g = p.manager("uac2", "off")
	g.setup()
	untilApplied(t, g, time.Now())
	g.restore()
	s := p.state(t)
	if s["link f1"] != "ffs.adb" || s["link f2"] != "" || s["idVendor"] != "0x18d1" || s["idProduct"] != "0x4ee7" ||
		s["UDC"] != "a600000.dwc3" || s["configs/b.1/strings/0x409/configuration"] != "adb" || s["function uac2.pcm"] != "" {
		t.Fatalf("after stop following a crash: %v", s)
	}
}

func TestGadgetNotRoot(t *testing.T) {
	p := newFakePhone(t, "uac2")
	p.env.root = false
	g := p.manager("auto", "auto")
	if g.setup() {
		t.Fatal("set up without root")
	}
	if s := g.state.Load(); s.problem != errNotRoot || len(p.fs.take()) != 0 {
		t.Fatalf("published %+v", s)
	}
}

func TestParseProps(t *testing.T) {
	got := parseProps("[sys.usb.controller]: [a600000.dwc3]\n[persist.sys.usb.config]: [mtp,adb]\n[empty]: []\ngarbage\n[ro.x]: [a]: [b]\n")
	want := map[string]string{"sys.usb.controller": "a600000.dwc3", "persist.sys.usb.config": "mtp,adb", "empty": "", "ro.x": "a]: [b"}
	if !maps.Equal(got, want) {
		t.Fatal(got)
	}
}

func TestCheckChangesNothing(t *testing.T) {
	p := newFakePhone(t, "uac2")
	must(t, os.WriteFile(p.env.osRelease, []byte("4.14.284-VantomKernel\n"), 0o644))
	before := p.state(t)
	var out bytes.Buffer
	check(p.env, t.TempDir(), &out)
	if after := p.state(t); !maps.Equal(after, before) {
		t.Fatalf("check changed the gadget: %v", after)
	}
	if ops := p.fs.take(); slices.ContainsFunc(ops, func(op string) bool { return strings.HasPrefix(op, "UDC=") }) {
		t.Fatalf("check touched the controller: %v", ops)
	}
	for _, line := range []string{
		"Kernel: 4.14.284-VantomKernel", "Running as root: yes", "USB controller: a600000.dwc3",
		"Computer speaker (uac2) can be created: yes", "Console speaker (uac1spk) can be created: no",
		"Console speaker module usb_f_uac1spk loaded: no", "USB audio input: none plugged in",
		"Verdict: Works with: Mac, PC, iPad. Not with consoles.",
	} {
		if !strings.Contains(out.String(), line+"\n") {
			t.Errorf("missing %q in:\n%s", line, out.String())
		}
	}
	p.env.root = false
	out.Reset()
	check(p.env, t.TempDir(), &out)
	if !strings.Contains(out.String(), "Verdict: Unknown. Run the check as root.\n") {
		t.Fatal(out.String())
	}

	// As root on a phone without usable gadget settings, whether or not the
	// console speaker module happens to be loaded.
	p.env.root = true
	p.env.configRoots = []string{filepath.Join(p.root, "missing")}
	for _, loaded := range []bool{false, true} {
		if loaded {
			must(t, os.MkdirAll(filepath.Join(p.env.modulesDir, "usb_f_uac1spk"), 0o755))
		}
		out.Reset()
		check(p.env, t.TempDir(), &out)
		if !strings.Contains(out.String(), "Verdict: This phone cannot be a USB speaker.") {
			t.Fatalf("module loaded=%t:\n%s", loaded, out.String())
		}
	}
}
