package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakeAsound writes a /proc/asound tree. Each card is "number id driver name"
// plus the entries under its cardN directory.
func fakeAsound(t *testing.T, cards string, entries map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "cards"), []byte(cards), 0o644))
	for name, content := range entries {
		path := filepath.Join(dir, name)
		if strings.HasSuffix(name, "/") {
			must(t, os.MkdirAll(path, 0o755))
			continue
		}
		must(t, os.MkdirAll(filepath.Dir(path), 0o755))
		must(t, os.WriteFile(path, []byte(content), 0o644))
	}
	return dir
}

const phoneCards = ` 0 [sm6150idpsndcar]: sm6150-idp-snd - sm6150-idp-snd-card
                      sm6150-idp-snd-card
 1 [UAC2Gadget     ]: UAC2_Gadget - UAC2_Gadget
                      UAC2_Gadget 0
`

const adapterCard = ` 2 [Receiver       ]: USB-Audio - USB Optical Receiver
                      Generic USB Optical Receiver at usb-xhci-hcd.0.auto-1, high speed
`

func numbers(list []captureCard) []int {
	var n []int
	for _, c := range list {
		n = append(n, c.number)
	}
	return n
}

func TestAutoCardsWithoutAdapterMatchOldDefault(t *testing.T) {
	for _, cards := range []string{phoneCards, " 0 [codec]: internal - Audio\n 2 [UAC1Gadget]: usb - Gadget\n 12 [g_audio]: USB Gadget\n                  UAC2Gadget PCM\n"} {
		asound := fakeAsound(t, cards, map[string]string{"card0/pcm0c/": "", "card0/pcm0p/": ""})
		old, err := cardNumber(cards, "UAC2Gadget,UAC1Gadget")
		must(t, err)
		got, err := newCardPicker().candidates(asound, "auto", 0)
		if err != nil || !slices.Equal(numbers(got), []int{old}) || got[0].adapter {
			t.Fatalf("auto picked %v, %v; the old default picks %d", got, err, old)
		}
	}
	asound := fakeAsound(t, " 0 [codec]: internal - Audio\n", nil)
	if _, err := newCardPicker().candidates(asound, "auto", 0); err == nil {
		t.Fatal("found a card where there is none")
	}
}

func TestAutoCardsPreferAdapter(t *testing.T) {
	asound := fakeAsound(t, phoneCards+adapterCard, map[string]string{
		"card2/usbid": "0d8c:0102\n", "card2/pcm0c/": "", "card2/pcm1c/": "",
	})
	got, err := newCardPicker().candidates(asound, "auto", 0)
	if err != nil || !slices.Equal(numbers(got), []int{2, 1}) {
		t.Fatal(got, err)
	}
	if a := got[0]; !a.adapter || a.device != 0 || a.id != "Receiver" || a.name != "USB Optical Receiver" || a.kind() != "adapter" {
		t.Fatalf("%+v", a)
	}
	if g := got[1]; g.adapter || g.id != "UAC2Gadget" || g.kind() != "gadget" {
		t.Fatalf("%+v", g)
	}
	// An explicit list keeps today's single choice.
	got, err = newCardPicker().candidates(asound, "UAC2Gadget,UAC1Gadget", 0)
	if err != nil || !slices.Equal(numbers(got), []int{1}) {
		t.Fatal(got, err)
	}
}

func TestAdapterNeedsCaptureAndHostDriver(t *testing.T) {
	for name, entries := range map[string]map[string]string{
		"playback only":       {"card2/usbid": "0d8c:0102\n", "card2/pcm0p/": ""},
		"no usbid":            {"card2/pcm0c/": ""},
		"gadget with a usbid": {"card1/usbid": "1d6b:0101\n", "card1/pcm0c/": ""},
	} {
		asound := fakeAsound(t, phoneCards+adapterCard, entries)
		got, err := newCardPicker().candidates(asound, "auto", 0)
		if err != nil || !slices.Equal(numbers(got), []int{1}) || got[0].adapter {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	// Kernels without the per-card pcm directories still list streams in /proc/asound/pcm.
	asound := fakeAsound(t, phoneCards+adapterCard, map[string]string{
		"card2/usbid": "0d8c:0102\n",
		"pcm":         "00-00: MultiMedia1 (*) :  : playback 1 : capture 1\n02-00: USB Audio : USB Audio : playback 1\n02-01: USB Audio : USB Audio : capture 1\n",
	})
	got, err := newCardPicker().candidates(asound, "auto", 0)
	if err != nil || !slices.Equal(numbers(got), []int{2, 1}) || got[0].device != 1 {
		t.Fatal(got, err)
	}
}

func TestAdapterFailures(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	plug := func(asound, usbbus string) {
		must(t, os.WriteFile(filepath.Join(asound, "cards"), []byte(phoneCards+adapterCard), 0o644))
		must(t, os.MkdirAll(filepath.Join(asound, "card2/pcm0c"), 0o755))
		must(t, os.WriteFile(filepath.Join(asound, "card2/usbid"), []byte("0d8c:0102\n"), 0o644))
		must(t, os.WriteFile(filepath.Join(asound, "card2/usbbus"), []byte(usbbus+"\n"), 0o644))
	}
	unplug := func(asound string) {
		must(t, os.WriteFile(filepath.Join(asound, "cards"), []byte(phoneCards), 0o644))
		must(t, os.RemoveAll(filepath.Join(asound, "card2")))
	}
	adapter := func(p *cardPicker, asound string) captureCard {
		got, err := p.candidates(asound, "auto", 0)
		must(t, err)
		if !got[0].adapter {
			t.Fatal("no adapter listed", got)
		}
		return got[0]
	}
	asound := fakeAsound(t, phoneCards, nil)
	plug(asound, "001/004")
	p := newCardPicker()
	if !p.usable(asound) {
		t.Fatal("adapter not usable before it failed")
	}

	// Ordinary open errors: not refused, logged once per distinct error, and
	// no idle switch to the card for a minute.
	now := time.Now()
	p.now = func() time.Time { return now }
	busy := errors.New("open /dev/snd/pcmC2D0c: device or resource busy")
	for range 3 {
		p.fail(adapter(p, asound), 48000, busy)
	}
	p.fail(adapter(p, asound), 48000, errors.New("open /dev/snd/pcmC2D0c: no such file or directory"))
	if n := strings.Count(out.String(), "could not be opened"); n != 2 || strings.Contains(out.String(), "does not accept") {
		t.Fatalf("logged:\n%s", out.String())
	}
	if p.usable(asound) || len(p.refusedPresent()) != 0 {
		t.Fatal("an open error counted as a refusal")
	}
	now = now.Add(time.Minute)
	if !p.usable(asound) {
		t.Fatal("not usable again after a minute")
	}

	// A refused format: marked, logged once, no longer usable.
	out.Reset()
	for range 3 {
		p.fail(adapter(p, asound), 48000, fmt.Errorf("HW_PARAMS rate=48000: %w", fmt.Errorf("%w: %w", errFormat, syscall.EINVAL)))
	}
	if n := strings.Count(out.String(), "does not accept 48000 Hz stereo"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, out.String())
	}
	if p.usable(asound) || !slices.Equal(p.refusedPresent(), []string{"Receiver"}) {
		t.Fatal("refused adapter still counted as usable", p.refusedPresent())
	}

	// Unplugged: forgotten, and the status no longer mentions it.
	unplug(asound)
	if p.usable(asound) || len(p.refusedPresent()) != 0 || len(p.refused)+len(p.failed)+len(p.retryAt) != 0 {
		t.Fatal(p.refusedPresent(), p.refused, p.failed, p.retryAt)
	}
	// Replugged: a fresh try, even before a scan sees it gone.
	plug(asound, "001/004")
	p.fail(adapter(p, asound), 48000, fmt.Errorf("%w", errFormat))
	plug(asound, "001/005")
	if !p.usable(asound) || len(p.refusedPresent()) != 0 {
		t.Fatal("replugged adapter still refused")
	}
}

// A fake card: an idle gadget card or an adapter delivering sound.
type fakeCard struct {
	card captureCard
}

func (f *fakeCard) Format() format     { return format{rate: 48000, period: 240, periods: 4} }
func (f *fakeCard) Close() error       { return nil }
func (f *fakeCard) label() sourceLabel { return sourceLabel{kind: f.card.kind(), card: f.card.id} }

// horizon as alsaSource has it with a 64-request queue: a gadget card's
// queue, nothing for an adapter.
func (f *fakeCard) horizon() time.Duration {
	if f.card.adapter {
		return 0
	}
	return 64 * time.Millisecond
}
func (f *fakeCard) ReadFrames(dst []frame) (int, error) {
	time.Sleep(5 * time.Millisecond)
	if !f.card.adapter {
		return 0, errIdle
	}
	return len(dst), nil
}

func TestOpenCards(t *testing.T) {
	asound := fakeAsound(t, phoneCards+adapterCard, map[string]string{"card2/usbid": "0d8c:0102\n", "card2/pcm0c/": ""})
	c := defaults()
	c.asound, c.pick = asound, newCardPicker()
	var tried []string
	failAdapter := errors.New("busy")
	open := func(_ config, card captureCard) (source, error) {
		tried = append(tried, card.id)
		if card.adapter && failAdapter != nil {
			return nil, failAdapter
		}
		return &fakeCard{card}, nil
	}
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	s, err := openCards(c, open)
	if err != nil || !slices.Equal(tried, []string{"Receiver", "UAC2Gadget"}) {
		t.Fatal(tried, err)
	}
	if _, ok := s.(*gadgetWatch); !ok || s.(labeled).label() != (sourceLabel{"gadget", "UAC2Gadget"}) {
		t.Fatalf("auto gadget source %T not watched for an adapter", s)
	}
	failAdapter = nil
	if s, err = openCards(c, open); err != nil || s.(labeled).label().kind != "adapter" {
		t.Fatal(s, err)
	}
	// An adapter has no queue of ours: 4 periods, unless -periods was given.
	var periods []int
	record := func(c config, card captureCard) (source, error) {
		periods = append(periods, c.periods)
		return nil, errors.New("busy")
	}
	c.periods = 16
	openCards(c, record)
	c.periodsSet = true
	openCards(c, record)
	if !slices.Equal(periods, []int{4, 16, 16, 16}) {
		t.Fatalf("periods asked for adapter, gadget: %v", periods)
	}
	c.periods, c.periodsSet = 4, false
	// An explicit list is not watched.
	c.cards = "UAC2Gadget"
	if s, err = openCards(c, open); err != nil {
		t.Fatal(err)
	} else if _, ok := s.(*gadgetWatch); ok {
		t.Fatal("explicit card list watched for an adapter")
	}
}

// On the default -cards auto path the gadget card is wrapped; it must still
// get the wait asked for (40 ms by default, which its 64 ms queue allows).
// An adapter keeps 20 ms.
func TestWaitFollowsQueueThroughAuto(t *testing.T) {
	quietLog(t)
	for _, tc := range []struct {
		cards string
		want  time.Duration
	}{{phoneCards, 40 * time.Millisecond}, {phoneCards + adapterCard, 20 * time.Millisecond}} {
		asound := fakeAsound(t, tc.cards, map[string]string{"card2/usbid": "0d8c:0102\n", "card2/pcm0c/": ""})
		c := defaults()
		c.asound, c.pick = asound, newCardPicker()
		open := func(c config, card captureCard) (source, error) { return &fakeCard{card}, nil }
		r := newRing(4800)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			capture(ctx, r, func() (source, error) { return openCards(c, open) }, false, 0)
		}()
		for deadline := time.Now().Add(2 * time.Second); r.info.Load() == nil; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("no source")
			}
		}
		if got := time.Duration(r.waitNS.Load()); got != tc.want {
			t.Errorf("wait %v, want %v", got, tc.want)
		}
		cancel()
		<-done
	}
}

func TestIdleGadgetGivesWayToAdapter(t *testing.T) {
	asound := fakeAsound(t, phoneCards, nil)
	c := defaults()
	c.asound, c.pick = asound, newCardPicker()
	open := func(c config, card captureCard) (source, error) { return &fakeCard{card}, nil }
	r := newRing(1920)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go capture(ctx, r, func() (source, error) { return openCards(c, open) }, false, 0)
	waitKind := func(kind string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			if info := r.info.Load(); info != nil && info.kind == kind {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("source never became %s", kind)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitKind("gadget")
	must(t, os.MkdirAll(filepath.Join(asound, "card2/pcm0c"), 0o755))
	must(t, os.WriteFile(filepath.Join(asound, "card2/usbid"), []byte("0d8c:0102\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(asound, "cards"), []byte(phoneCards+adapterCard), 0o644))
	waitKind("adapter")
	for deadline := time.Now().Add(time.Second); r.snapshot().in == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no frames from the adapter")
		}
	}
}

// sizedCard is a gadget card whose driver takes at most most periods.
type sizedCard struct {
	card    captureCard
	periods int
}

func (f *sizedCard) Format() format {
	return format{rate: 48000, period: 240, periods: f.periods, buffer: 240 * f.periods}
}
func (f *sizedCard) Close() error           { return nil }
func (f *sizedCard) label() sourceLabel     { return sourceLabel{kind: f.card.kind(), card: f.card.id} }
func (f *sizedCard) horizon() time.Duration { return lateHorizon(64, f.Format()) }
func (f *sizedCard) ReadFrames(dst []frame) (int, error) {
	time.Sleep(5 * time.Millisecond)
	return 0, errIdle
}

// A driver that refuses the 16 periods derived from 64 requests gets fewer,
// down to 4. The wait stays within what the accepted buffer holds, and the
// status shows the buffer, with a message when it is smaller than the queue.
func TestBufferStepsDown(t *testing.T) {
	log := quietLog(t)
	for _, tc := range []struct {
		most, periods int
		wait          time.Duration
		small         bool
	}{{16, 16, 40 * time.Millisecond, false}, {8, 8, 40 * time.Millisecond, true}, {6, 6, 30 * time.Millisecond, true}, {4, 4, 20 * time.Millisecond, true}, {3, 0, 0, false}} {
		asound := fakeAsound(t, phoneCards, nil)
		c := defaults()
		c.kind, c.asound, c.pick = "alsa", asound, newCardPicker()
		c.deriveBuffers()
		c.deriveWait()
		var tries atomic.Int32
		open := func(c config, card captureCard) (source, error) {
			tries.Add(1)
			if c.periods > tc.most {
				return nil, fmt.Errorf("HW_PARAMS periods=%d: %w", c.periods, errFormat)
			}
			return &sizedCard{card, c.periods}, nil
		}
		r := newRing(c.rate * c.ringMS / 1000)
		r.gadgetWait = c.wait
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			capture(ctx, r, func() (source, error) { return openCards(c, open) }, false, 0)
		}()
		for deadline := time.Now().Add(time.Second); tc.periods > 0 && r.snapshot().source != capturing || tc.periods == 0 && tries.Load() < 13; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("no source, or not tried")
			}
		}
		if tc.periods == 0 {
			if r.info.Load() != nil || tries.Load() != 13 {
				t.Errorf("at most 3 periods: source %v after %d tries, want none after 13 (16 down to 4)", r.info.Load(), tries.Load())
			}
		} else {
			st := &statusSource{started: time.Now(), ring: r, rate: 48000, requests: 64, pick: c.pick}
			rep := st.report(time.Now())
			small := slices.ContainsFunc(rep.Messages, func(m message) bool { return m.Code == "small_buffer" })
			if rep.Source.Periods != tc.periods || rep.Source.BufferMS != float64(5*tc.periods) || rep.Source.QueueMS != 64 ||
				time.Duration(r.waitNS.Load()) != tc.wait || small != tc.small {
				t.Errorf("at most %d periods: %+v, wait %v, small-buffer message %t", tc.most, rep.Source, time.Duration(r.waitNS.Load()), small)
			}
		}
		cancel()
		<-done
	}
	if !strings.Contains(log.String(), "the driver refused 16 periods; using 8") {
		t.Errorf("no log line for the smaller buffer:\n%s", log.String())
	}
}
