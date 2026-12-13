package main

// USB speaker mode, ported from up() in tools/gadget_audio.sh: the same
// steps, in the same order, with the same values. The comments there say why
// each value is what it is.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// configFS is the part of the file system the gadget code changes. Tests
// replace it with a fake that behaves like configfs.
type configFS interface {
	Mkdir(path string) error
	Rmdir(path string) error
	Symlink(target, link string) error
	Remove(path string) error
	Write(path, value string) error
	Read(path string) (string, error)
	ReadDir(path string) ([]os.DirEntry, error)
	Readlink(path string) (string, error)
	Exists(path string) bool
}

type osFS struct{}

func (osFS) Mkdir(p string) error                    { return os.Mkdir(p, 0o755) }
func (osFS) Rmdir(p string) error                    { return syscall.Rmdir(p) }
func (osFS) Symlink(target, link string) error       { return os.Symlink(target, link) }
func (osFS) Remove(p string) error                   { return os.Remove(p) }
func (osFS) Write(p, value string) error             { return writeAttr(p, value) }
func (osFS) Read(p string) (string, error)           { return readAttr(p) }
func (osFS) ReadDir(p string) ([]os.DirEntry, error) { return os.ReadDir(p) }
func (osFS) Readlink(p string) (string, error)       { return os.Readlink(p) }
func (osFS) Exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func readAttr(p string) (string, error) {
	b, err := os.ReadFile(p)
	return strings.TrimSpace(string(b)), err
}

// writeAttr stores a configfs or sysfs attribute in one write, as echo does.
func writeAttr(path, value string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.Write([]byte(value + "\n"))
	return errors.Join(err, f.Close())
}

// gadgetEnv holds everything outside the process that the gadget code
// reads or changes, so that tests can point it at a temporary tree.
type gadgetEnv struct {
	configRoots []string // usb_gadget directories, in order of preference
	udcDir      string   // /sys/class/udc
	modulesDir  string   // /sys/module
	osRelease   string   // /proc/sys/kernel/osrelease
	fs          configFS
	props       func() map[string]string // Android system properties; nil map if unavailable
	root        bool
	unsupported error // why gadget setup cannot work on this system at all
}

var (
	errNotRoot      = errors.New("not running as root")
	errNoGadget     = errors.New("no USB gadget settings (configfs usb_gadget) found")
	errNoController = errors.New("no USB controller found")
	errNoFunction   = errors.New("neither the uac1spk nor the uac2 function can be created")
)

type gadgetPaths struct{ dir, config, controller string }

func (p gadgetPaths) function(name string) string { return filepath.Join(p.dir, "functions", name) }

// locate finds the gadget (g1 by preference), its configuration (b.1 by
// preference) and the USB controller.
func (e gadgetEnv) locate(props map[string]string) (gadgetPaths, error) {
	if e.unsupported != nil {
		return gadgetPaths{}, e.unsupported
	}
	var p gadgetPaths
	for _, root := range e.configRoots {
		if p.dir = pickDir(e.fs, root, "g1"); p.dir != "" {
			break
		}
	}
	if p.dir == "" {
		return p, errNoGadget
	}
	if p.config = pickDir(e.fs, filepath.Join(p.dir, "configs"), "b.1"); p.config == "" {
		return p, errNoGadget
	}
	if p.controller = e.controller(props); p.controller == "" {
		return p, errNoController
	}
	return p, nil
}

// controller is sys.usb.controller, or else the only entry in the udc directory.
func (e gadgetEnv) controller(props map[string]string) string {
	if name := props["sys.usb.controller"]; name != "" && !strings.ContainsAny(name, "/\n") {
		return name
	}
	entries, err := e.fs.ReadDir(e.udcDir)
	if err != nil || len(entries) != 1 {
		return ""
	}
	return entries[0].Name()
}

// controllerState reads the controller's state: "configured" once a host has
// set the device up.
func (e gadgetEnv) controllerState(name string) string {
	if name == "" {
		return ""
	}
	s, _ := e.fs.Read(filepath.Join(e.udcDir, name, "state"))
	return s
}

func pickDir(cfs configFS, dir, prefer string) string {
	entries, err := cfs.ReadDir(dir)
	if err != nil {
		return ""
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			if e.Name() == prefer {
				return filepath.Join(dir, prefer)
			}
			dirs = append(dirs, e.Name())
		}
	}
	if len(dirs) == 1 {
		return filepath.Join(dir, dirs[0])
	}
	return ""
}

// canCreate creates and removes a probe instance of a function. nil means
// it could not be told, for example without root.
func (e gadgetEnv) canCreate(p gadgetPaths, function string) *bool {
	dir := p.function(function + ".probe")
	err := e.fs.Mkdir(dir)
	if errors.Is(err, fs.ErrPermission) {
		return nil
	}
	ok := err == nil || errors.Is(err, fs.ErrExist)
	if err == nil {
		if err := e.fs.Rmdir(dir); err != nil {
			log.Printf("gadget: could not remove the probe %s: %v", dir, err)
		}
	}
	return &ok
}

// usbDebugging reports whether Android has USB debugging on and adbd's USB
// side ready. The first is persist.sys.usb.config (Android writes "adb"
// there when the setting is on) or sys.usb.config; the second is
// sys.usb.ffs.ready, which adbd sets once its USB endpoints exist. Linking
// adb before that would make the bind fail.
func usbDebugging(props map[string]string) (bool, string) {
	if !listHas(props["persist.sys.usb.config"], "adb") && !listHas(props["sys.usb.config"], "adb") {
		return false, "USB debugging is off"
	}
	if props["sys.usb.ffs.ready"] != "1" {
		return false, "USB debugging is on but adb is not ready on USB yet"
	}
	return true, "USB debugging is on"
}

func listHas(list, item string) bool {
	for v := range strings.SplitSeq(list, ",") {
		if strings.TrimSpace(v) == item {
			return true
		}
	}
	return false
}

// parseProps reads the output of getprop: lines of "[name]: [value]".
func parseProps(out string) map[string]string {
	props := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), "]: [")
		if ok && strings.HasPrefix(name, "[") && strings.HasSuffix(value, "]") {
			props[name[1:]] = value[:len(value)-1]
		}
	}
	return props
}

type savedLink struct{ name, function string }

// linkedFunctions lists the f* links of a configuration and the function
// directory each points to.
func linkedFunctions(cfs configFS, config string) []savedLink {
	entries, _ := cfs.ReadDir(config)
	var links []savedLink
	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 || !strings.HasPrefix(e.Name(), "f") {
			continue
		}
		target, err := cfs.Readlink(filepath.Join(config, e.Name()))
		if err == nil {
			links = append(links, savedLink{e.Name(), filepath.Base(target)})
		}
	}
	return links
}

func hasFunction(links []savedLink, function string) bool {
	for _, l := range links {
		if l.function == function {
			return true
		}
	}
	return false
}

// otherMode returns the first linked function that is neither adb nor one
// of ours, or "" when the setup is plain: adb alone, or nothing. That is the
// state Android is in with "No data transfer" chosen, and the one the bridge
// takes over. Anything else (file transfer, tethering, MIDI, PTP, accessory,
// vendor modes) was chosen on purpose, and the bridge stands back.
//
// Only the links decide. sys.usb.config says the same on the test phone,
// but phones that set USB up through Android's gadget HAL can keep the value
// init copied from persist.sys.usb.config at boot, such as "mtp,adb", which
// would keep the speaker off for good. If Android has chosen a mode but not
// linked it yet, the bridge may apply once more; Android's links then
// replace it and the bridge stands back.
func otherMode(links []savedLink) string {
	for _, l := range links {
		if l.function != "ffs.adb" && l.function != "uac2.pcm" && l.function != "uac1spk.pcm" {
			return l.function
		}
	}
	return ""
}

// modeName names a USB function the way Android's USB settings do.
func modeName(function string) string {
	kind, instance, _ := strings.Cut(function, ".")
	if kind == "ffs" {
		kind = instance // FunctionFS instances such as ffs.mtp
	}
	switch {
	case kind == "mtp":
		return "file transfer"
	case kind == "ptp":
		return "PTP"
	case kind == "rndis" || kind == "ncm" || strings.Contains(function, "rndis"):
		return "USB tethering"
	case kind == "midi":
		return "MIDI"
	}
	return "another USB mode"
}

type gadgetSnapshot struct {
	links []savedLink
	attrs [][2]string // path, value; written back in this order
	udc   string      // controller to bind after putting the rest back; empty to leave it unbound
}

// gadgetState is what the manager last did, for /v1/status. What is on the
// port right now is read separately (usbObserver). A new value is published
// after each change.
type gadgetState struct {
	requested, function, controller string
	applied, adb                    bool   // our setup is in place as far as the manager knows, with adb
	other                           string // the function Android linked that made the manager stand back
	reapplies, failures             int
	problem                         error
	uac1spk, uac2                   *bool
}

// USB requests the speaker function keeps queued (req_number). Each holds
// 1 ms of sound, so they bridge that long a delay in the USB event handling.
// Both kernels accept far more (the Class 1 module refuses only 0 and values
// over about 21.9 million at bind, the Class 2 function any 32-bit number,
// where 0 queues nothing), so the limit comes from the ALSA side instead
// (maxRequests in main.go).
const defaultRequests = 64

// gadgetMaxPeriods: the gadget's ALSA side allows at most BUFF_SIZE_MAX /
// PRD_SIZE_MAX periods, 16 pages over 1 (kmod/reference/u_audio.c).
const gadgetMaxPeriods = 16

type gadgetManager struct {
	env                gadgetEnv
	requested, adbMode string
	rate, requests     int
	gadgetTiming

	paths      gadgetPaths
	uac1spk    *bool
	uac2       *bool
	function   string // uac1spk, uac2, or "" when there is nothing to apply
	adb        bool
	applied    bool // our setup is in place and must be put back on stop
	saved      gadgetSnapshot
	lastApply  time.Time
	gap        time.Duration
	probed     bool // the functions were probed and ours chosen
	ever       bool // an apply was attempted
	reapplies  int  // attempts because something outside changed our setup
	failures   int  // attempts that failed, the first one included
	lastFailed bool
	standing   string // Android's function that made us stand back, or ""
	problem    error

	// Whether adb is wanted while it is off, from properties read at most
	// every 10 seconds.
	adbWanted  bool
	adbChecked time.Time

	// The port as the last checks saw it: its state, when that state was
	// first seen, and at how many checks in a row.
	port      string
	portSince time.Time
	portSeen  int

	// Android's account of a change (see androidBusy).
	busyPair   string
	busySince  time.Time
	busyLogged bool
	stalePair  string

	state atomic.Pointer[gadgetState]
}

// gadgetTiming holds the manager's waits. Tests shorten them.
type gadgetTiming struct {
	interval   time.Duration // between checks of the port
	quiet      time.Duration // the same plain port state at every check for this long before an apply
	staleAfter time.Duration // Android's properties that say "busy" this long through quiet links are stale
	minGap     time.Duration // between two attempts
	waitHost   time.Duration // for a host to configure the device after a bind
}

var gadgetTimes = gadgetTiming{interval: 2 * time.Second, quiet: 6 * time.Second, staleAfter: 20 * time.Second,
	minGap: 5 * time.Second, waitHost: 20 * time.Second}

func newGadgetManager(env gadgetEnv, requested, adbMode string, rate int) *gadgetManager {
	g := &gadgetManager{env: env, requested: requested, adbMode: adbMode, rate: rate, requests: defaultRequests, gadgetTiming: gadgetTimes}
	g.gap = g.minGap
	g.publish()
	return g
}

func (g *gadgetManager) publish() {
	g.state.Store(&gadgetState{requested: g.requested, function: g.function, controller: g.paths.controller,
		applied: g.applied, adb: g.applied && g.adb, other: g.standing, reapplies: g.reapplies, failures: g.failures,
		problem: g.problem, uac1spk: g.uac1spk, uac2: g.uac2})
}

// stuck reports whether a USB operation stopped returning (see boundedFS).
// From then on the manager leaves USB alone.
func (g *gadgetManager) stuck() bool {
	s, ok := g.env.fs.(interface{ Stuck() string })
	if !ok || s.Stuck() == "" {
		return false
	}
	if !errors.Is(g.problem, errStuck) {
		g.problem = errStuck
		g.publish()
	}
	return true
}

// standBack leaves USB to Android while another mode is set on purpose.
func (g *gadgetManager) standBack(other string) {
	if g.standing != other {
		log.Printf("gadget: USB is set to %s on the phone (%s linked); the speaker stays off until USB is set back", modeName(other), other)
	}
	g.standing, g.applied = other, false
	g.publish()
}

// setup finds the gadget and the controller. It changes nothing and probes
// nothing: tick does both, once the port is plain and quiet. It reports
// whether there is anything to do.
func (g *gadgetManager) setup() bool {
	defer func() {
		g.stuck()
		g.publish()
	}()
	if !g.env.root && g.env.unsupported == nil {
		g.problem = errNotRoot
		log.Printf("gadget: not set up: %v", g.problem)
		return false
	}
	var err error
	if g.paths, err = g.env.locate(g.env.props()); err != nil {
		g.problem = err
		log.Printf("gadget: not set up: %v", err)
		return false
	}
	return true
}

// choose probes which functions the kernel can create and picks ours. It
// runs once, right before the first apply.
func (g *gadgetManager) choose() bool {
	g.probed = true
	g.uac1spk = g.env.canCreate(g.paths, "uac1spk")
	g.uac2 = g.env.canCreate(g.paths, "uac2")
	yes := func(b *bool) bool { return b != nil && *b }
	switch {
	case g.requested == "auto" && yes(g.uac1spk):
		g.function = "uac1spk"
	case g.requested == "auto" && yes(g.uac2):
		g.function = "uac2"
	case g.requested == "auto":
		g.problem = errNoFunction
	case g.requested == "uac1spk" && !yes(g.uac1spk):
		g.problem = errors.New("the uac1spk function cannot be created (its kernel module is not loaded)")
	case g.requested == "uac2" && !yes(g.uac2):
		g.problem = errors.New("the uac2 function cannot be created")
	default:
		g.function = g.requested
	}
	if g.function == "" {
		log.Printf("gadget: not set up: %v", g.problem)
	}
	return g.function != ""
}

// tick looks at the port and applies the setup when it should. Android
// rewrites the gadget on cable events and when someone picks a USB mode, and
// passes through plain-looking states on the way: no links and no binding,
// or adb alone. So the manager is patient. It applies only
//   - when the same plain port state (links and binding) has been seen at
//     every check for at least quiet (6 s, four checks), and never at fewer
//     than three; any change starts the count again, and so does an attempt;
//   - when the gap since the last attempt has passed;
//   - and while Android's own properties do not say a change is under way
//     (androidBusy). Properties only ever make it wait.
//
// If Android has another mode set, it stands back until that ends. Probing
// and choosing the function also wait for the first apply, so nothing is
// touched while Android is in another mode. It reports whether it applied.
func (g *gadgetManager) tick(now time.Time) bool {
	if g.probed && g.function == "" || g.stuck() {
		return false
	}
	links := g.configLinks()
	udc, _ := g.env.fs.Read(filepath.Join(g.paths.dir, "UDC"))
	if g.stuck() {
		return false
	}
	g.watch(now, links, udc)
	ours := g.function != "" && hasFunction(links, g.function+".pcm")
	if !ours {
		if other := otherMode(links); other != "" {
			g.standBack(other)
			return false
		}
	}
	if g.standing != "" {
		log.Printf("gadget: USB is no longer set to %s on the phone; the speaker comes back once USB is quiet", modeName(g.standing))
		g.standing = ""
		g.publish()
	}
	if ours && udc == g.paths.controller && !g.adbMissing(now) {
		return false
	}
	if g.portSeen < 3 || now.Sub(g.portSince) < g.quiet || now.Sub(g.lastApply) < g.gap {
		return false
	}
	props := g.env.props()
	if g.androidBusy(props, now) {
		return false
	}
	if !g.probed && !g.choose() {
		g.publish()
		return false
	}
	if !g.ever || !hasFunction(links, g.function+".pcm") {
		// What a stop puts back: Android's setup as it is now.
		g.saved = g.snapshot(props)
	}
	switch {
	case !g.ever:
		log.Printf("gadget: USB has been plain and quiet for %v; setting up %s", now.Sub(g.portSince).Round(time.Second), g.function)
	case g.lastFailed:
		log.Printf("gadget: trying the %s setup again", g.function)
	default:
		g.reapplies++
		log.Printf("gadget: USB setup changed from outside or adb is wanted now; applying it again (%d)", g.reapplies)
	}
	g.ever = true
	g.reapply(props, now)
	g.publish()
	return true
}

// watch counts the checks in a row that saw the same port state.
func (g *gadgetManager) watch(now time.Time, links []savedLink, udc string) {
	port := "udc=" + udc
	for _, l := range links {
		port += " " + l.name + "=" + l.function
	}
	if port != g.port || g.portSeen == 0 {
		g.port, g.portSince, g.portSeen, g.busyLogged = port, now, 0, false
	}
	g.portSeen++
}

// androidBusy reads Android's own account of a USB change, only ever as a
// reason to wait. sys.usb.config is what was asked for and sys.usb.state what
// init has applied: they differ while init works, and an asked-for function
// other than adb means a mode is on its way.
//
// Phones that set USB up through the gadget HAL can keep values from boot in
// these properties, such as "mtp,adb". So a pair that says "busy" and is
// read unchanged for staleAfter (20 s) while the links stay plain and quiet
// is taken as stale and ignored from then on, until it changes. A real
// change links its functions within a second or two.
func (g *gadgetManager) androidBusy(props map[string]string, now time.Time) bool {
	if props == nil {
		return false
	}
	asked, state := props["sys.usb.config"], props["sys.usb.state"]
	pair := fmt.Sprintf("sys.usb.config=%q sys.usb.state=%q", asked, state)
	if pair == g.stalePair {
		return false
	}
	busy := asked != state
	for f := range strings.SplitSeq(asked, ",") {
		busy = busy || f != "" && f != "adb" && f != "none"
	}
	if !busy {
		return false
	}
	if pair != g.busyPair {
		g.busyPair, g.busySince = pair, now
	}
	if now.Sub(g.busySince) >= g.staleAfter && now.Sub(g.portSince) >= g.staleAfter {
		log.Printf("gadget: %s stayed the same through %v of quiet USB; taking them as out of date", pair, g.staleAfter)
		g.stalePair = pair
		return false
	}
	if !g.busyLogged {
		log.Printf("gadget: waiting, Android is changing USB (%s)", pair)
		g.busyLogged = true
	}
	return true
}

// adbMissing reports that adb is wanted but not on the cable: USB debugging
// was switched on, or adbd was not ready at the last apply. An owner with
// adb over USB only would otherwise be locked out. The reverse, adb on the
// cable but no longer wanted, needs no check: adbd stopping unbinds the
// gadget, and the next apply decides again. Acting on a momentary "not
// ready" while adbd restarts would take adb away for nothing.
func (g *gadgetManager) adbMissing(now time.Time) bool {
	if g.adb || !g.applied || g.adbMode != "auto" {
		return false
	}
	if g.adbChecked.IsZero() || now.Sub(g.adbChecked) >= 10*time.Second {
		on, _ := usbDebugging(g.env.props())
		g.adbWanted = on && g.env.fs.Exists(g.paths.function("ffs.adb"))
		g.adbChecked = now
	}
	return g.adbWanted
}

func (g *gadgetManager) reapply(props map[string]string, now time.Time) {
	since := now.Sub(g.lastApply)
	g.lastApply, g.portSeen = now, 0 // the next quiet stretch starts after this attempt
	g.adb = g.wantADB(props)
	g.adbWanted, g.adbChecked = g.adb, now
	err := g.apply()
	g.problem, g.lastFailed = err, err != nil
	switch {
	case err != nil:
		g.failures++
		g.gap = min(2*g.gap, 5*time.Minute)
		log.Printf("gadget: %s setup failed, put the previous USB setup back: %v", g.function, err)
	case since < time.Minute:
		// Something keeps undoing the setup. Back off rather than fight it.
		g.gap = min(2*g.gap, 5*time.Minute)
	default:
		g.gap = g.minGap
	}
	if err == nil {
		log.Printf("gadget: %s set up on %s, adb %s", g.function, g.paths.controller, map[bool]string{true: "kept", false: "off"}[g.adb])
	}
}

func (g *gadgetManager) wantADB(props map[string]string) bool {
	if !g.env.fs.Exists(g.paths.function("ffs.adb")) {
		return false
	}
	switch g.adbMode {
	case "keep":
		return true
	case "off":
		return false
	}
	if props == nil {
		// No properties to go by: follow what Android had linked.
		on := g.linked("ffs.adb")
		log.Printf("gadget: system properties unavailable; adb %s as Android had it", map[bool]string{true: "kept", false: "off"}[on])
		return on
	}
	on, why := usbDebugging(props)
	log.Printf("gadget: %s, so adb is %s", why, map[bool]string{true: "kept next to the speaker", false: "off (speaker alone)"}[on])
	return on
}

func (g *gadgetManager) configLinks() []savedLink { return linkedFunctions(g.env.fs, g.paths.config) }

func (g *gadgetManager) linked(function string) bool { return hasFunction(g.configLinks(), function) }

func (g *gadgetManager) attrPaths() []string {
	var paths []string
	for _, name := range []string{"idVendor", "idProduct", "bDeviceClass", "bDeviceSubClass", "bDeviceProtocol"} {
		paths = append(paths, filepath.Join(g.paths.dir, name))
	}
	return append(paths, filepath.Join(g.paths.config, "strings", "0x409", "configuration"))
}

// snapshot records the links, ids, device class, configuration string and
// controller binding before we change them.
func (g *gadgetManager) snapshot(props map[string]string) gadgetSnapshot {
	var s gadgetSnapshot
	leftover := false
	for _, l := range g.configLinks() {
		if l.function == "uac2.pcm" || l.function == "uac1spk.pcm" {
			leftover = true
			continue
		}
		s.links = append(s.links, l)
	}
	if leftover || len(s.links) == 0 {
		// Nothing usable to put back: our own setup from a run that did not
		// stop cleanly, or Android caught between removing its links and
		// adding new ones. Put back plain adb, as gadget_audio.sh down does,
		// if adb is ready. Otherwise no setup would bind; Android sets USB
		// up again at its next change, at the latest when the cable is
		// plugged in again.
		if leftover {
			log.Print("gadget: found a USB speaker setup left from an earlier run")
		}
		s.links = nil
		if on, _ := usbDebugging(props); on && g.env.fs.Exists(g.paths.function("ffs.adb")) {
			s.links = []savedLink{{"f1", "ffs.adb"}}
			for i, v := range []string{"0x18d1", "0x4ee7", "0x00", "0x00", "0x00", "adb"} {
				s.attrs = append(s.attrs, [2]string{g.attrPaths()[i], v})
			}
			s.udc = g.paths.controller
		}
		return s
	}
	for _, path := range g.attrPaths() {
		if v, err := g.env.fs.Read(path); err == nil {
			s.attrs = append(s.attrs, [2]string{path, v})
		}
	}
	// Android binds whenever it has linked functions. Links without a
	// binding are a change it had not finished.
	s.udc = g.paths.controller
	return s
}

func (g *gadgetManager) unbind() error {
	udc := filepath.Join(g.paths.dir, "UDC")
	if v, err := g.env.fs.Read(udc); err != nil || v == "" {
		return err
	}
	return g.env.fs.Write(udc, "none")
}

// clearLinks removes the f* links and our own function directories.
func (g *gadgetManager) clearLinks() {
	for _, l := range g.configLinks() {
		if err := g.env.fs.Remove(filepath.Join(g.paths.config, l.name)); err != nil {
			log.Printf("gadget: %v", err)
		}
	}
	for _, f := range []string{"uac2.pcm", "uac1spk.pcm"} {
		if dir := g.paths.function(f); g.env.fs.Exists(dir) {
			if err := g.env.fs.Rmdir(dir); err != nil {
				log.Printf("gadget: %v", err)
			}
		}
	}
}

// apply is up() from gadget_audio.sh. On failure it puts the snapshot back.
func (g *gadgetManager) apply() (err error) {
	cfs, p, fn := g.env.fs, g.paths, g.function
	if err := g.unbind(); err != nil {
		return fmt.Errorf("unbind: %w", err)
	}
	g.applied = true // from here on, a stop has something to put back
	defer func() {
		if err != nil {
			g.restore()
		}
	}()
	g.clearLinks()
	F := p.function(fn + ".pcm")
	if err := cfs.Mkdir(F); err != nil {
		return err
	}
	set := func(path, value string) {
		if err := cfs.Write(path, value); err != nil {
			// The script carries on past a failed write; so does this.
			log.Printf("gadget: write %s: %v", path, err)
		}
	}
	rate := strconv.Itoa(g.rate)
	set(filepath.Join(F, "c_chmask"), "3")
	set(filepath.Join(F, "c_srate"), rate)
	set(filepath.Join(F, "c_ssize"), "2")
	set(filepath.Join(F, "req_number"), strconv.Itoa(g.requests))
	class := []string{"0x00", "0x00", "0x00"}
	if fn == "uac2" {
		set(filepath.Join(F, "p_chmask"), "3")
		set(filepath.Join(F, "p_srate"), rate)
		set(filepath.Join(F, "p_ssize"), "2")
		class = []string{"0xEF", "0x02", "0x01"}
	}
	for i, name := range []string{"bDeviceClass", "bDeviceSubClass", "bDeviceProtocol"} {
		set(filepath.Join(p.dir, name), class[i])
	}
	set(filepath.Join(p.dir, "idVendor"), "0x1d6b")
	if err := cfs.Symlink(F, filepath.Join(p.config, "f1")); err != nil {
		return err
	}
	product, configuration := "0x0101", fn
	if g.adb {
		if err := cfs.Symlink(p.function("ffs.adb"), filepath.Join(p.config, "f2")); err != nil {
			return err
		}
		product, configuration = "0x0105", fn+"+adb"
		if fn == "uac2" {
			product = "0x0104"
		}
	}
	set(filepath.Join(p.dir, "idProduct"), product)
	set(filepath.Join(p.config, "strings", "0x409", "configuration"), configuration)
	if err := cfs.Write(filepath.Join(p.dir, "UDC"), p.controller); err != nil {
		return fmt.Errorf("bind %s: %w", p.controller, err)
	}
	return nil
}

// restore puts back the recorded USB setup.
func (g *gadgetManager) restore() {
	if !g.applied {
		return
	}
	g.applied = false
	if err := g.unbind(); err != nil {
		log.Printf("gadget: restore: unbind: %v", err)
	}
	g.clearLinks()
	for _, l := range g.saved.links {
		if err := g.env.fs.Symlink(g.paths.function(l.function), filepath.Join(g.paths.config, l.name)); err != nil {
			log.Printf("gadget: restore: %v", err)
		}
	}
	for _, a := range g.saved.attrs {
		if err := g.env.fs.Write(a[0], a[1]); err != nil {
			log.Printf("gadget: restore: %v", err)
		}
	}
	if g.saved.udc != "" {
		if err := g.env.fs.Write(filepath.Join(g.paths.dir, "UDC"), g.saved.udc); err != nil {
			log.Printf("gadget: restore: bind %s: %v", g.saved.udc, err)
		}
	}
}

// waitConfigured waits for a host to configure the device, without failing if
// none is attached.
func (g *gadgetManager) waitConfigured(ctx context.Context) bool {
	deadline := time.Now().Add(g.waitHost)
	for !g.stuck() {
		if g.env.controllerState(g.paths.controller) == "configured" {
			log.Print("gadget: a host configured the device")
			return true
		}
		if time.Now().After(deadline) {
			log.Printf("gadget: no host configured the device within %v; it will be used when one does", g.waitHost)
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(500 * time.Millisecond):
		}
	}
	return false
}

// run sets USB up, keeps it applied, and puts back what was there when ctx
// ends. done is closed once that is finished.
func (g *gadgetManager) run(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	if !g.setup() {
		return
	}
	t := time.NewTicker(g.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			switch {
			case g.stuck():
				log.Print("gadget: USB settings stopped answering, so nothing is put back")
			case g.applied:
				g.restore()
				log.Print("gadget: put back the USB setup found at start")
			}
			g.publish()
			return
		case now := <-t.C:
			if g.tick(now) && g.applied {
				g.waitConfigured(ctx)
			}
		}
	}
}
