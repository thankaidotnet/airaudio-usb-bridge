package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"flag"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

func defaults() config {
	var c config
	c.flags(flag.NewFlagSet("test", flag.ContinueOnError))
	return c
}

func TestLinux414ABI(t *testing.T) {
	for name, pair := range map[string][2]uintptr{
		"frame":    {unsafe.Sizeof(frame{}), 4},
		"interval": {unsafe.Sizeof(interval{}), 12},
		"hw":       {unsafe.Sizeof(hwParams{}), 608}, "sw": {unsafe.Sizeof(swParams{}), 136},
		"xfer": {unsafe.Sizeof(transfer{}), 24}, "intervals": {unsafe.Offsetof(hwParams{}.Intervals), 260},
		"rmask": {unsafe.Offsetof(hwParams{}.Rmask), 512}, "fifo": {unsafe.Offsetof(hwParams{}.FifoSize), 536},
		"avail_min": {unsafe.Offsetof(swParams{}.AvailMin), 16}, "boundary": {unsafe.Offsetof(swParams{}.Boundary), 64},
		"buf": {unsafe.Offsetof(transfer{}.Buffer), 8}, "frames": {unsafe.Offsetof(transfer{}.Frames), 16},
		"HW_PARAMS": {hwRequest, 0xc2604111}, "SW_PARAMS": {swRequest, 0xc0884113},
		"READI_FRAMES": {readRequest, 0x80184151}, "PREPARE": {prepareRequest, 0x4140},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s: %#x want %#x", name, pair[0], pair[1])
		}
	}
}

func TestCardSelection(t *testing.T) {
	cards := " 0 [codec    ]: internal - Audio\n                 soc audio\n 2 [UAC1Gadget]: usb - Gadget\n 12 [g_audio]: USB Gadget\n                  UAC2Gadget PCM\n"
	for names, want := range map[string]int{"UAC2Gadget,UAC1Gadget": 12, " uac1 , UAC2": 2, "soc audio": 0} {
		got, err := cardNumber(cards, names)
		if err != nil || got != want {
			t.Fatalf("%s: %d, %v", names, got, err)
		}
	}
	if _, err := cardNumber(cards, ",missing"); err == nil {
		t.Fatal("matched missing card")
	}
}

func TestWAVHeader(t *testing.T) {
	for rate, fields := range map[int]string{44100: "44ac000010b10200", 48000: "80bb000000ee0200"} {
		want, err := hex.DecodeString("52494646ffffffff57415645666d74201000000001000200" + fields + "0400100064617461ffffffff")
		if err != nil {
			t.Fatal(err)
		}
		got := wavHeader(rate)
		if !bytes.Equal(got[:], want) {
			t.Fatalf("%d: %x want %x", rate, got, want)
		}
	}
}

func TestResampler(t *testing.T) {
	const level = 28000
	design := newFilter(48000, 44100)
	for _, frequency := range []int{1000, 22500} {
		r := design.stream()
		input := make([]frame, 48000)
		for i := range input {
			input[i][0] = int16(math.Round(level * math.Sin(2*math.Pi*float64(i*frequency)/48000)))
		}
		var out []frame
		for part := range slices.Chunk(input, 137) {
			out = append(out, r.process(part, nil)...)
		}
		if len(out) != 44100 {
			t.Fatalf("%d Hz: %d frames", frequency, len(out))
		}
		var energy float64
		var crossings int
		var prev int16
		steady := out[4410:39690]
		for _, f := range steady {
			if f[1] != 0 {
				t.Fatal("leakage into silent channel")
			}
			if f[0] > 0 && prev <= 0 {
				crossings++
			}
			energy += float64(f[0]) * float64(f[0])
			prev = f[0]
		}
		gain := 10 * math.Log10(energy/float64(len(steady))/(level*level/2))
		hz := float64(crossings) * 44100 / float64(len(steady))
		t.Logf("input=%d Hz output=%d frames level=%.2f dB relative to input", frequency, len(out), gain)
		if frequency == 1000 && (math.Abs(hz-1000) > 2 || math.Abs(gain) > 0.05) {
			t.Fatalf("passband %.2f Hz %.2f dB", hz, gain)
		}
		if frequency == 22500 && gain > -60 {
			t.Fatalf("stopband %.2f dB", gain)
		}
	}
	input := []frame{{-32768, 32767}, {32767, -32768}, {-1, 1}, {}}
	for _, rate := range []int{44100, 48000} {
		if got := newFilter(rate, rate).stream().process(input, nil); !slices.Equal(got, input) {
			t.Fatal("equal-rate samples changed")
		}
	}
}

func TestRing(t *testing.T) {
	r := newRing(4)
	r.put([]frame{{1, 0}, {2, 0}, {3, 0}})
	got := make([]frame, 4)
	if n, _ := r.take(got[:2]); n != 2 || got[0][0] != 1 || got[1][0] != 2 {
		t.Fatal("wrong first read", got)
	}
	r.put([]frame{{4, 0}, {5, 0}, {6, 0}, {7, 0}})
	if n, index := r.take(got); n != 4 || index != 3 || !slices.Equal(got, []frame{{4, 0}, {5, 0}, {6, 0}, {7, 0}}) {
		t.Fatal("wrong wrap/drop", got, index)
	}
	r.put([]frame{{8, 0}})
	r.put([]frame{{9, 0}, {10, 0}, {11, 0}, {12, 0}, {13, 0}, {14, 0}})
	if n, _ := r.take(got); n != 4 || !slices.Equal(got, []frame{{11, 0}, {12, 0}, {13, 0}, {14, 0}}) {
		t.Fatal("wrong oversize write", got)
	}
	r.overrun()
	if s := r.snapshot(); s.in != 14 || s.out != 10 || s.dropped != 4 || s.overruns != 1 {
		t.Fatal(s)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 10000 {
			r.put(got)
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("full ring blocked capture")
	}
	if r.snapshot().dropped != 40000 {
		t.Fatal(r.snapshot())
	}
}

func TestFilePlaysWholeFramesAtSourceRate(t *testing.T) {
	c := defaults()
	c.kind = "file"
	c.period = 480
	c.path = filepath.Join(t.TempDir(), "capture.raw")
	samples := bytes.Repeat([]byte{0, 128, 255, 127}, c.period*5+1)
	if err := os.WriteFile(c.path, samples, 0600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	src, err := c.open()
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	buf := make([]frame, c.period)
	count := 0
	for {
		n, err := src.ReadFrames(buf)
		for _, f := range buf[:n] {
			if f != (frame{-32768, 32767}) {
				t.Fatal(f)
			}
		}
		count += n
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(start); elapsed < 49*time.Millisecond || elapsed > time.Second || count != 2401 {
		t.Fatalf("%d frames in %s", count, elapsed)
	}
}

func TestTonePatterns(t *testing.T) {
	c := defaults()
	c.kind = "tone"
	c.rate = 8000
	c.period = c.rate
	for _, pattern := range []string{"click", "bursts"} {
		c.pattern = pattern
		src, err := c.open()
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]frame, c.period)
		if _, err := src.ReadFrames(buf); err != nil {
			t.Fatal(err)
		}
		src.Close()
		for i, f := range buf {
			var want frame
			if pattern == "click" && i%4000 == 0 {
				want = frame{28000, 28000}
			}
			if pattern == "bursts" && i%4000 < 2000 {
				want[i/4000] = int16(math.Round(16000 * math.Sin(math.Pi*float64(i%8)/4)))
			}
			if f != want {
				t.Fatalf("%s frame %d: %v want %v", pattern, i, f, want)
			}
		}
	}
}

// A late read is made up like a sound card's: within the hardware buffer the
// schedule is kept and the frames come at once; a longer stall loses time.
func TestPacedSourceKeepsRealTimeAcrossShortStalls(t *testing.T) {
	c := defaults()
	c.kind = "tone"
	period := duration(c.period, c.rate)
	for _, tc := range []struct {
		late int // periods behind schedule when the read starts
		kept bool
	}{{1, true}, {c.periods - 1, true}, {c.periods + 2, false}} {
		opened, err := c.open()
		if err != nil {
			t.Fatal(err)
		}
		s := opened.(*pacedSource)
		due := time.Now().Add(-time.Duration(tc.late) * period)
		s.due = due
		start := time.Now()
		if n, err := s.ReadFrames(make([]frame, c.period)); n != c.period || err != nil {
			t.Fatal(n, err)
		}
		if took := time.Since(start); took > period/2 {
			t.Fatalf("%d periods late: the read waited %v", tc.late, took)
		}
		if kept := s.due.Equal(due.Add(period)); kept != tc.kept {
			t.Fatalf("%d periods late: schedule kept=%t, want %t", tc.late, kept, tc.kept)
		}
	}
}

func TestPeriodFlags(t *testing.T) {
	for _, tc := range []struct {
		source               string
		rate, period, ringMS int
		wantError            string
	}{
		{"tone", 48000, 47, 40, "at least 1 ms"},
		{"tone", 48000, 48, 40, ""},
		{"file", 44100, 44, 40, "at least 1 ms"},
		{"file", 44100, 45, 40, ""},
		{"alsa", 48000, 1, 40, ""},
		{"alsa", 48000, 4800, 40, "-ring-ms"},
		{"file", 48000, 4800, 100, ""},
	} {
		c := defaults()
		c.kind, c.rate, c.period, c.ringMS, c.path = tc.source, tc.rate, tc.period, tc.ringMS, "capture.raw"
		err := c.validate()
		if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestPacedSourceFractionalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := defaults()
		c.kind, c.rate, c.period = "tone", 44100, 50
		src, err := c.open()
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		buf := make([]frame, c.period)
		start := time.Now()
		for range c.rate / c.period {
			if _, err := src.ReadFrames(buf); err != nil {
				t.Fatal(err)
			}
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("44100 frames took %v on the test clock", elapsed)
		}
	})
}
