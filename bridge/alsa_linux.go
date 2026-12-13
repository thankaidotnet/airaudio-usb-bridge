//go:build linux && (arm64 || amd64)

package main

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

// Shorter than the kernel's ten seconds, so a timed-out read always counts.
const idleReadTimeout = 5 * time.Second

type alsaSource struct {
	format
	fd      int
	card    captureCard
	queueMS int // USB requests queued for a gadget card
}

// horizon: a gadget card's sound arrives late in full up to its queue of
// requests, each 1 ms, as far as the buffer the driver accepted holds it;
// an adapter's within one period.
func (s *alsaSource) horizon() time.Duration {
	if s.card.adapter {
		return 0
	}
	return lateHorizon(s.queueMS, s.format)
}

func (s *alsaSource) Format() format { return s.format }
func (s *alsaSource) Close() error   { return syscall.Close(s.fd) }
func (s *alsaSource) label() sourceLabel {
	return sourceLabel{kind: s.card.kind(), card: s.card.id}
}

func ioctl(fd int, request uintptr, arg unsafe.Pointer) error {
	for {
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), request, uintptr(arg))
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return errno
		}
		return nil
	}
}

func openALSA(c config) (source, error) { return openCards(c, openCard) }

func openCard(c config, card captureCard) (source, error) {
	path := fmt.Sprintf("/dev/snd/pcmC%dD%dc", card.number, card.device)
	// Like tinyalsa: a busy device fails at once instead of blocking the
	// open, and reads block as before.
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	s := &alsaSource{fd: fd, card: card, queueMS: c.knownQueue()}
	if err := syscall.SetNonblock(fd, false); err != nil {
		s.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := s.configure(c); err != nil {
		s.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func (s *alsaSource) configure(c config) error {
	hw := hardware(c)
	if err := ioctl(s.fd, hwRequest, unsafe.Pointer(&hw)); err != nil {
		// EINVAL: the card has no configuration with these values.
		if err == syscall.EINVAL {
			err = fmt.Errorf("%w: %w", errFormat, err)
		}
		return fmt.Errorf("HW_PARAMS rate=%d period>=%d periods=%d: %w", c.rate, c.period, c.periods, err)
	}
	s.format = format{
		rate: int(hw.Intervals[rateParam].Min), period: int(hw.Intervals[periodParam].Min),
		periods: int(hw.Intervals[periodsParam].Min), buffer: int(hw.Intervals[bufferParam].Min),
	}
	if s.rate != c.rate || s.period < c.period || s.periods != c.periods || s.buffer < s.period || hw.Intervals[channelsParam].Min != 2 {
		return fmt.Errorf("%w: unexpected HW_PARAMS %+v channels=%d", errFormat, s.format, hw.Intervals[channelsParam].Min)
	}
	// Stop at one hardware buffer so that a capture overrun produces EPIPE
	// and we resume at the live edge. The kernel returns its pointer boundary.
	sw := swParams{
		TstampMode: 1, PeriodStep: 1, AvailMin: uint64(s.period), XferAlign: uint64(max(1, s.period/2)),
		StartThreshold: 1, StopThreshold: uint64(s.buffer), Boundary: uint64(s.buffer),
	}
	if err := ioctl(s.fd, swRequest, unsafe.Pointer(&sw)); err != nil {
		return fmt.Errorf("SW_PARAMS: %w", err)
	}
	if err := ioctl(s.fd, prepareRequest, nil); err != nil {
		return fmt.Errorf("PREPARE: %w", err)
	}
	return nil
}

func (s *alsaSource) ReadFrames(dst []frame) (int, error) {
	req := transfer{Frames: uint64(len(dst)), Buffer: unsafe.Pointer(unsafe.SliceData(dst))}
	began := time.Now()
	err := ioctl(s.fd, readRequest, unsafe.Pointer(&req))
	runtime.KeepAlive(dst)
	if err == nil && req.Result < 0 {
		err = syscall.Errno(-req.Result)
	}
	// A blocking read gives up with EIO after ten seconds without frames.
	// That is what a connected host that is not playing looks like. The
	// stream is still running, so the caller reads again and misses nothing
	// when the host starts. An EIO that comes back at once is a real fault.
	if errors.Is(err, syscall.EIO) && time.Since(began) >= idleReadTimeout {
		return 0, errIdle
	}
	if errors.Is(err, syscall.EPIPE) {
		if e := ioctl(s.fd, prepareRequest, nil); e != nil {
			return 0, errors.Join(errOverrun, fmt.Errorf("PREPARE: %w", e))
		}
		return 0, errOverrun
	}
	if err != nil {
		return 0, fmt.Errorf("READI_FRAMES: %w", err)
	}
	if req.Result <= 0 || req.Result > int64(len(dst)) {
		return 0, fmt.Errorf("READI_FRAMES returned %d", req.Result)
	}
	return int(req.Result), nil
}

const traceClockName = "boottime_ns"

func traceTime() (int64, error) {
	var ts syscall.Timespec
	const clockBoottime = 7
	_, _, errno := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockBoottime, uintptr(unsafe.Pointer(&ts)), 0)
	if errno != 0 {
		return 0, errno
	}
	return ts.Nano(), nil
}
