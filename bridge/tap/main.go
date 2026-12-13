//go:build linux

// Command tap reads the bridge's stream the way AirAudio does and prints the
// boot-clock time at which each click reached it. Pair its lines with the
// bridge's -trace lines to get the delay through the bridge.
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"net/http"
	"syscall"
	"unsafe"
)

func boottime() int64 {
	var ts syscall.Timespec
	const clockBoottime = 7
	syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockBoottime, uintptr(unsafe.Pointer(&ts)), 0)
	return ts.Nano()
}

func main() {
	url := flag.String("url", "http://127.0.0.1:47000/v1/pcm?rate=44100", "stream to read")
	threshold := flag.Int("threshold", 8192, "absolute sample value that counts as a click")
	quiet := flag.Int("quiet", 4410, "frames below the threshold before the next click counts")
	flag.Parse()

	resp, err := http.Get(*url)
	if err != nil {
		log.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Fatalf("status %s", resp.Status)
	}

	const header, frameBytes = 44, 4
	buf := make([]byte, 0, 1<<16)
	chunk := make([]byte, 1<<14)
	skip := header
	var frame, lastLoud int64 = 0, -1 << 40
	for {
		n, err := resp.Body.Read(chunk)
		stamp := boottime()
		data := chunk[:n]
		if skip > 0 {
			drop := min(skip, len(data))
			data, skip = data[drop:], skip-drop
		}
		buf = append(buf, data...)
		whole := len(buf) / frameBytes * frameBytes
		for i := 0; i < whole; i += frameBytes {
			l := int(int16(binary.LittleEndian.Uint16(buf[i:])))
			r := int(int16(binary.LittleEndian.Uint16(buf[i+2:])))
			if max(l, -l, r, -r) >= *threshold {
				if frame-lastLoud > int64(*quiet) {
					fmt.Printf("tap boottime_ns=%d frame=%d read_frames=%d\n", stamp, frame, whole/frameBytes)
				}
				lastLoud = frame
			}
			frame++
		}
		buf = append(buf[:0], buf[whole:]...)
		if err != nil {
			log.Fatalf("stream ended after %d frames: %v", frame, err)
		}
	}
}
