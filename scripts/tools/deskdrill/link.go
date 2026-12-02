package main

import (
	"net"
	"sync"
	"time"
)

/*
A pretended slow link, at the bytes the network carries.

The drill reads through slowConn, which lets bytes in from the control plane
no faster than the link's rate and a one-way delay after that, as a router
in front of a slow line would (tc netem's rate and delay). What it carries
is the TLS records, the WebSocket framing and whatever compression the two
ends agreed, not the messages after they are unpacked: a session that sends
fewer bytes for the same screen is faster behind it, as it is behind a real
link.

The router's queue is bounded (slowQueue): once it is full the drill stops
reading the socket, TCP's window closes, and the control plane's writes
wait, as they would. Times are kept on the link's own clock, so a sleep that
wakes late (Windows' timer is 15.6 ms) delays a chunk without slowing the
link down.
*/

// slowQueue is how many bytes the pretended router holds before the
// sender has to wait: about three quarters of a second at 500 kbit/s.
const slowQueue = 48 << 10

// slowChunk is the most read from the socket at once, about a packet.
const slowChunk = 1460

type slowPacket struct {
	b  []byte
	at time.Time // when it has crossed the link
}

type slowConn struct {
	net.Conn
	rate  int // bits a second
	delay time.Duration

	in      chan slowPacket
	readErr error
	// held is what the reader has been handed but not yet copied out.
	held []byte
	once sync.Once
	// queued counts the bytes waiting in in, against slowQueue.
	mu     sync.Mutex
	cond   *sync.Cond
	queued int
	closed bool
}

func newSlowConn(c net.Conn, rateBits int, delay time.Duration) *slowConn {
	s := &slowConn{Conn: c, rate: rateBits, delay: delay, in: make(chan slowPacket, slowQueue/64)}
	s.cond = sync.NewCond(&s.mu)
	go s.pump()
	return s
}

// pump reads the socket into the queue, timing each chunk across the link.
func (s *slowConn) pump() {
	var free time.Time // when the link has finished sending what it has
	for {
		buf := make([]byte, slowChunk)
		n, err := s.Conn.Read(buf)
		if n > 0 {
			s.mu.Lock()
			for s.queued+n > slowQueue && !s.closed {
				s.cond.Wait()
			}
			if s.closed {
				s.mu.Unlock()
				return
			}
			s.queued += n
			s.mu.Unlock()
			now := time.Now()
			if free.Before(now) {
				free = now
			}
			free = free.Add(time.Duration(float64(n*8) / float64(s.rate) * float64(time.Second)))
			s.in <- slowPacket{b: buf[:n], at: free.Add(s.delay)}
		}
		if err != nil {
			s.readErr = err
			close(s.in)
			return
		}
	}
}

func (s *slowConn) Read(p []byte) (int, error) {
	if len(s.held) == 0 {
		pk, ok := <-s.in
		if !ok {
			return 0, s.readErr
		}
		if d := time.Until(pk.at); d > 0 {
			time.Sleep(d)
		}
		s.mu.Lock()
		s.queued -= len(pk.b)
		s.cond.Broadcast()
		s.mu.Unlock()
		s.held = pk.b
	}
	n := copy(p, s.held)
	s.held = s.held[n:]
	return n, nil
}

func (s *slowConn) Close() error {
	s.once.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	return s.Conn.Close()
}
