package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unsafe"
)

// Linux v4.14 include/uapi/sound/asound.h, LP64 ABI. These declarations
// are also compiled on the Mac so the layout tests run on the build host.
type interval struct{ Min, Max, Flags uint32 }

type hwParams struct {
	Flags                                        uint32
	Masks                                        [3][8]uint32
	ReservedMasks                                [5][8]uint32
	Intervals                                    [12]interval
	ReservedIntervals                            [9]interval
	Rmask, Cmask, Info, Msbits, RateNum, RateDen uint32
	FifoSize                                     uint64
	Reserved                                     [64]byte
}

type swParams struct {
	TstampMode                                         int32
	PeriodStep, SleepMin                               uint32
	AvailMin, XferAlign, StartThreshold, StopThreshold uint64
	SilenceThreshold, SilenceSize, Boundary            uint64
	Proto, TstampType                                  uint32
	Reserved                                           [56]byte
}

type transfer struct {
	Result int64
	Buffer unsafe.Pointer
	Frames uint64
}

// Arm64 uses the generic Linux _IOC encoding: direction in bits 30..31,
// payload size in 16..29, type 'A' and the ALSA request number below.
const (
	hwRequest      = 0xc0004111 | unsafe.Sizeof(hwParams{})<<16
	swRequest      = 0xc0004113 | unsafe.Sizeof(swParams{})<<16
	prepareRequest = 0x4140
	readRequest    = 0x80004151 | unsafe.Sizeof(transfer{})<<16
)

// Indices relative to SNDRV_PCM_HW_PARAM_FIRST_INTERVAL (8).
const (
	channelsParam = 2
	rateParam     = 3
	periodParam   = 5
	periodsParam  = 7
	bufferParam   = 9
)

func hardware(c config) hwParams {
	const all = ^uint32(0)
	hw := hwParams{Rmask: all, Info: all}
	hw.Masks[0][0] = 1 << 3 // RW_INTERLEAVED
	hw.Masks[1][0] = 1 << 2 // S16_LE
	hw.Masks[2][0] = 1      // STD subformat
	for i := range hw.Intervals {
		hw.Intervals[i].Max = all
	}
	exact := func(i, n int) { hw.Intervals[i] = interval{uint32(n), uint32(n), 1 << 2} }
	exact(channelsParam, 2)
	exact(rateParam, c.rate)
	exact(periodsParam, c.periods)
	// Like tinyalsa, request the smallest supported period >= the target.
	hw.Intervals[periodParam].Min = uint32(c.period)
	return hw
}

var cardHeader = regexp.MustCompile(`(?m)^\s*([0-9]+)\s+\[[^\]\n]*\]\s*:`)

func cardNumber(cards, fragments string) (int, error) {
	matches := cardHeader.FindAllStringSubmatchIndex(cards, -1)
	for name := range strings.SplitSeq(fragments, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		for i, m := range matches {
			end := len(cards)
			if i+1 < len(matches) {
				end = matches[i+1][0]
			}
			if strings.Contains(strings.ToLower(cards[m[0]:end]), name) {
				return strconv.Atoi(cards[m[2]:m[3]])
			}
		}
	}
	return 0, fmt.Errorf("no capture card matching %q in /proc/asound/cards", fragments)
}
