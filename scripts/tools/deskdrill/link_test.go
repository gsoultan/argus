package main

import (
	"io"
	"net"
	"testing"
	"time"
)

// The pretended link carries bytes at its rate, after its delay, and a
// sender faster than it waits rather than filling memory.
func TestSlowConnCarriesAtTheLinksRate(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	const size = 96 << 10 // twice the queue, so the sender has to wait
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write(make([]byte, size))
	}()
	raw, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c := newSlowConn(raw, 4_000_000, 50*time.Millisecond)
	defer c.Close()
	start := time.Now()
	n, err := io.Copy(io.Discard, c)
	took := time.Since(start)
	if err != nil || n != size {
		t.Fatalf("read %d: %v", n, err)
	}
	// 96 KiB at 4 Mbit/s is 197 ms, and 50 ms of delay.
	want := time.Duration(float64(size*8)/4e6*float64(time.Second)) + 50*time.Millisecond
	if took < want-20*time.Millisecond || took > want+150*time.Millisecond {
		t.Fatalf("took %v, want about %v", took, want)
	}
}
