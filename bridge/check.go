package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// check prints what this phone supports. It changes nothing that lasts: the
// probe functions it creates are removed again and the controller is never
// unbound.
func check(env gadgetEnv, asound string, w io.Writer) {
	f := checkFacts{root: env.root}
	f.release, _ = readAttr(env.osRelease)
	f.paths, f.unusable = env.locate(env.props())
	if f.unusable == nil && env.root {
		f.uac2, f.uac1spk = env.canCreate(f.paths, "uac2"), env.canCreate(f.paths, "uac1spk")
	}
	f.look(env, asound)
	writeCheck(w, f)
}

// checkFacts is what the check prints. The report fills it without probing:
// the speaker types as the gadget manager found them.
type checkFacts struct {
	release       string
	root          bool
	paths         gadgetPaths
	unusable      error
	uac1spk, uac2 *bool
	module        bool
	adapters      []captureCard
}

// look reads what can be read at any time without changing anything.
func (f *checkFacts) look(env gadgetEnv, asound string) {
	_, err := os.Stat(filepath.Join(env.modulesDir, "usb_f_uac1spk"))
	f.module = err == nil
	cards, _ := os.ReadFile(filepath.Join(asound, "cards"))
	f.adapters = adapters(asound, string(cards))
}

func writeCheck(w io.Writer, f checkFacts) {
	yes := func(b *bool) bool { return b != nil && *b }
	can := func(b *bool) string {
		switch {
		case b == nil:
			return "unknown"
		case *b:
			return "yes"
		}
		return "no"
	}
	fmt.Fprintf(w, "pcm-bridge %s check\n", version)
	if f.release != "" {
		fmt.Fprintf(w, "Kernel: %s\n", f.release)
	}
	fmt.Fprintf(w, "Running as root: %s\n", map[bool]string{true: "yes", false: "no"}[f.root])
	if f.paths.dir != "" {
		fmt.Fprintf(w, "USB gadget settings: %s\n", f.paths.dir)
	}
	if f.unusable != nil {
		fmt.Fprintf(w, "USB gadget settings: not usable (%v)\n", f.unusable)
	} else {
		fmt.Fprintf(w, "USB controller: %s\n", f.paths.controller)
	}
	fmt.Fprintf(w, "Computer speaker (uac2) can be created: %s\n", can(f.uac2))
	fmt.Fprintf(w, "Console speaker (uac1spk) can be created: %s\n", can(f.uac1spk))
	fmt.Fprintf(w, "Console speaker module usb_f_uac1spk loaded: %s\n", map[bool]string{true: "yes", false: "no"}[f.module])
	if len(f.adapters) == 0 {
		fmt.Fprintln(w, "USB audio input: none plugged in")
	}
	for _, a := range f.adapters {
		fmt.Fprintf(w, "USB audio input: %s (%s), read before the USB speaker\n", a.id, a.name)
	}
	switch {
	case yes(f.uac1spk):
		fmt.Fprintln(w, "Verdict: Works with: Mac, PC, iPad. Consoles: expected to work, not tested on one yet.")
	case yes(f.uac2):
		fmt.Fprintln(w, "Verdict: Works with: Mac, PC, iPad. Not with consoles.")
	case f.uac2 != nil || f.unusable != nil && f.root:
		fmt.Fprintln(w, "Verdict: This phone cannot be a USB speaker. A USB audio input plugged into the phone, such as an optical adapter, may still work.")
	default:
		fmt.Fprintln(w, "Verdict: Unknown. Run the check as root.")
	}
}
