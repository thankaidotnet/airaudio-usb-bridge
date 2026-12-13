package main

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The card names of the two USB gadget functions, in the order -cards
// used before auto existed.
const gadgetCards = "UAC2Gadget,UAC1Gadget"

// A sound card the daemon may capture from.
type captureCard struct {
	number, device int
	id, name       string // the bracketed id and the short name in /proc/asound/cards
	adapter        bool   // a USB capture device, the phone being the USB host
	key            string // id and USB id, to recognise an adapter across replugs
}

func (c captureCard) kind() string {
	if c.adapter {
		return "adapter"
	}
	return "gadget"
}

var cardLine = regexp.MustCompile(`(?m)^\s*([0-9]+)\s+\[([^\]\n]*)\]\s*:\s*(.*)$`)

// adapters lists the cards of the kernel's USB host audio driver that have a
// capture stream. That driver, and only it, gives a card a usbid file. Cards
// whose description mentions a gadget are skipped whatever they claim.
func adapters(asound, cards string) []captureCard {
	var found []captureCard
	matches := cardLine.FindAllStringSubmatchIndex(cards, -1)
	for i, m := range matches {
		end := len(cards)
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		if strings.Contains(strings.ToLower(cards[m[0]:end]), "gadget") {
			continue
		}
		number, err := strconv.Atoi(cards[m[2]:m[3]])
		if err != nil {
			continue
		}
		dir := filepath.Join(asound, fmt.Sprintf("card%d", number))
		usbid, err := os.ReadFile(filepath.Join(dir, "usbid"))
		if err != nil {
			continue
		}
		// usbbus holds the USB device number, which changes on every replug.
		usbbus, _ := os.ReadFile(filepath.Join(dir, "usbbus"))
		device, ok := captureDevice(asound, number)
		if !ok {
			continue
		}
		id := strings.TrimSpace(cards[m[4]:m[5]])
		name := cards[m[6]:m[7]]
		if _, short, ok := strings.Cut(name, " - "); ok {
			name = short
		}
		found = append(found, captureCard{number: number, device: device, id: id, name: strings.TrimSpace(name),
			adapter: true, key: fmt.Sprintf("%d/%s/%s/%s", number, id, strings.TrimSpace(string(usbid)), strings.TrimSpace(string(usbbus)))})
	}
	return found
}

// captureDevice finds the lowest capture PCM of a card, from the per-card
// pcmNc directories or, if the kernel lists no such directories, /proc/asound/pcm.
func captureDevice(asound string, card int) (int, bool) {
	best := -1
	entries, _ := os.ReadDir(filepath.Join(asound, fmt.Sprintf("card%d", card)))
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "pcm") || !strings.HasSuffix(name, "c") {
			continue
		}
		if d, err := strconv.Atoi(name[3 : len(name)-1]); err == nil && (best < 0 || d < best) {
			best = d
		}
	}
	if best >= 0 {
		return best, true
	}
	pcm, _ := os.ReadFile(filepath.Join(asound, "pcm"))
	for line := range strings.SplitSeq(string(pcm), "\n") {
		var c, d int
		if _, err := fmt.Sscanf(line, "%d-%d:", &c, &d); err != nil || c != card || !strings.Contains(line, ": capture") {
			continue
		}
		if best < 0 || d < best {
			best = d
		}
	}
	return best, best >= 0
}

// errFormat marks a card that will not capture in the daemon's format.
var errFormat = errors.New("format refused")

var errAdapterPlugged = errors.New("a USB audio input was plugged in; switching to it")

// cardPicker remembers what happened to each adapter. One that refused the
// format is reported once and no longer pulls the source away from the
// gadget card. One that failed to open for another reason is tried again,
// at most once a minute from an idle gadget card. Both are forgotten when
// the card is gone from a scan, and a replugged card has a new key.
type cardPicker struct {
	mu      sync.Mutex
	now     func() time.Time
	refused map[string]string    // key -> card id
	failed  map[string]string    // key -> last other open error, as logged
	retryAt map[string]time.Time // key -> no idle switch to it before then
	present []string             // ids of refused adapters seen in the last scan
}

func newCardPicker() *cardPicker {
	return &cardPicker{now: time.Now, refused: map[string]string{}, failed: map[string]string{}, retryAt: map[string]time.Time{}}
}

// candidates returns the cards to try, in order. With "auto", adapters come
// first and then the one gadget card the old default list selects.
func (p *cardPicker) candidates(asound, fragments string, device int) ([]captureCard, error) {
	b, err := os.ReadFile(filepath.Join(asound, "cards"))
	if err != nil {
		return nil, err
	}
	cards := string(b)
	auto := strings.TrimSpace(fragments) == "auto"
	var list []captureCard
	if auto {
		list = adapters(asound, cards)
		p.seen(list)
		fragments = gadgetCards
	}
	if n, err := cardNumber(cards, fragments); err == nil {
		c := captureCard{number: n, device: device, id: cardID(cards, n)}
		if !auto {
			// An explicit list keeps today's choice; only the label differs.
			for _, a := range adapters(asound, cards) {
				c.adapter = c.adapter || a.number == n
			}
		}
		if !slices.ContainsFunc(list, func(a captureCard) bool { return a.number == n }) {
			list = append(list, c)
		}
	}
	if len(list) == 0 {
		if auto {
			return nil, fmt.Errorf("no USB audio input and no capture card matching %q in /proc/asound/cards", gadgetCards)
		}
		return nil, fmt.Errorf("no capture card matching %q in /proc/asound/cards", fragments)
	}
	return list, nil
}

func cardID(cards string, n int) string {
	for _, m := range cardLine.FindAllStringSubmatch(cards, -1) {
		if m[1] == strconv.Itoa(n) {
			return strings.TrimSpace(m[2])
		}
	}
	return ""
}

// seen forgets every adapter that is not in the scan.
func (p *cardPicker) seen(list []captureCard) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	here := map[string]bool{}
	p.present = p.present[:0]
	for _, c := range list {
		here[c.key] = true
		if id, ok := p.refused[c.key]; ok {
			p.present = append(p.present, id)
		}
	}
	for _, m := range []map[string]string{p.refused, p.failed} {
		maps.DeleteFunc(m, func(key, _ string) bool { return !here[key] })
	}
	maps.DeleteFunc(p.retryAt, func(key string, _ time.Time) bool { return !here[key] })
}

// fail handles an adapter that would not open. Only a refused format marks
// it as refused; any other error is an ordinary retry, logged when it changes.
func (p *cardPicker) fail(c captureCard, rate int, err error) {
	refused := errors.Is(err, errFormat)
	if p != nil {
		p.mu.Lock()
		var known bool
		if refused {
			_, known = p.refused[c.key]
			p.refused[c.key] = c.id
			if !known {
				p.present = append(p.present, c.id)
			}
		} else {
			known = p.failed[c.key] == err.Error()
			p.failed[c.key] = err.Error()
			p.retryAt[c.key] = p.now().Add(time.Minute)
		}
		p.mu.Unlock()
		if known {
			return
		}
	}
	if refused {
		log.Printf("The USB audio input %q does not accept %d Hz stereo 16-bit sound, so the bridge cannot use it (%v).", c.id, rate, err)
	} else {
		log.Printf("The USB audio input %q could not be opened (%v); the bridge tries again.", c.id, err)
	}
}

// usable reports whether an adapter is plugged in that has not refused the
// format and did not fail to open within the last minute.
func (p *cardPicker) usable(asound string) bool {
	b, err := os.ReadFile(filepath.Join(asound, "cards"))
	if err != nil {
		return false
	}
	list := adapters(asound, string(b))
	p.seen(list)
	if p == nil {
		return len(list) > 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range list {
		_, bad := p.refused[c.key]
		if !bad && !p.now().Before(p.retryAt[c.key]) {
			return true
		}
	}
	return false
}

// refusedPresent lists refused adapters that were plugged in at the last scan.
func (p *cardPicker) refusedPresent() []string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.present...)
}

// knownQueue is the gadget's USB queue in ms as far as the daemon knows it:
// with -gadget off someone else set the gadget up, and its queue is not
// known, so nothing is counted on to arrive late.
func (c config) knownQueue() int {
	if c.gadget == "off" {
		return 0
	}
	return c.requests
}

// lateHorizon is how late a gadget card's sound can arrive in full: its
// queue of requests (1 ms each), as far as the ALSA buffer holds it.
func lateHorizon(queueMS int, f format) time.Duration {
	return min(time.Duration(queueMS)*time.Millisecond, duration(f.buffer, f.rate))
}

// openSized opens a card with the derived buffer. A driver that refuses
// that many periods gets fewer, down to 4; a count given with -periods is
// used as it is.
func openSized(c config, card captureCard, open func(config, captureCard) (source, error)) (source, error) {
	asked := c.periods
	for {
		s, err := open(c, card)
		if err == nil && c.periods != asked {
			log.Printf("card %s: the driver refused %d periods; using %d", card.id, asked, c.periods)
		}
		if err == nil || c.periodsSet || c.periods <= 4 || !errors.Is(err, errFormat) {
			return s, err
		}
		c.periods--
	}
}

// openCards opens the first candidate card that works.
func openCards(c config, open func(config, captureCard) (source, error)) (source, error) {
	cards, err := c.pick.candidates(c.asound, c.cards, c.device)
	if err != nil {
		return nil, err
	}
	for _, card := range cards {
		var s source
		c := c
		if card.adapter && !c.periodsSet {
			c.periods = 4 // no queue of ours to make room for
		}
		if s, err = openSized(c, card, open); err == nil {
			if !card.adapter && strings.TrimSpace(c.cards) == "auto" {
				return &gadgetWatch{s, func() bool { return c.pick.usable(c.asound) }}, nil
			}
			return s, nil
		}
		if card.adapter {
			c.pick.fail(card, c.rate, err)
		}
	}
	return nil, err
}

// gadgetWatch passes a gadget card's reads through. An adapter on the
// phone's only port means no USB host can reach the gadget, so its card goes
// idle; then a usable adapter takes over.
type gadgetWatch struct {
	source
	adapterPlugged func() bool
}

func (s *gadgetWatch) ReadFrames(dst []frame) (int, error) {
	n, err := s.source.ReadFrames(dst)
	if err == errIdle && s.adapterPlugged() {
		return n, errAdapterPlugged
	}
	return n, err
}

func (s *gadgetWatch) horizon() time.Duration {
	if l, ok := s.source.(lateSource); ok {
		return l.horizon()
	}
	return 0
}

func (s *gadgetWatch) label() sourceLabel {
	if l, ok := s.source.(labeled); ok {
		return l.label()
	}
	return sourceLabel{}
}
