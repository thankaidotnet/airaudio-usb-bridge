package main

import (
	"net"
	"testing"
)

// The writer as ServeHTTP builds it allocates nothing per chunk, at the
// largest chunk of each layout and rate.
func TestSocketWriterAllocatesNothing(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	must(t, err)
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 1<<16)
		for {
			if _, err := c.Read(buf); err != nil {
				return
			}
		}
	}()
	c, err := net.Dial("tcp4", l.Addr().String())
	must(t, err)
	defer c.Close()
	raw, err := c.(*net.TCPConn).SyscallConn()
	must(t, err)
	for _, tc := range []struct{ rate, pairs int }{{44100, 1}, {48000, 1}, {44100, 3}, {48000, 3}} {
		most := chunkLimit(48000, tc.rate) * tc.pairs
		w := socketWriter(raw, most)
		frames := make([]frame, most)
		if n := testing.AllocsPerRun(500, func() { w.send(frames) }); n != 0 {
			t.Errorf("%d Hz, %d pairs: %v allocations per chunk", tc.rate, tc.pairs, n)
		}
	}
}
