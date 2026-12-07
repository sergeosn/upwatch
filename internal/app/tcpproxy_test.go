package app

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// tcpProxy forwards every accepted connection to the address that target
// returns at that moment. The outage test (S-5, NFR-6) points the app at it,
// because a restarted testcontainers container gets a new host port: the
// proxy re-reads the current port for each new connection, so the app's DSN
// stays valid across the restart. When target fails or the dial fails, the
// client connection is closed at once, which the app sees as an unreachable
// database.
type tcpProxy struct {
	ln     net.Listener
	target func(ctx context.Context) (string, error)
	ctx    context.Context
	cancel context.CancelFunc

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	wg    sync.WaitGroup
}

// newTCPProxy listens on 127.0.0.1 and stops when the test ends.
func newTCPProxy(t *testing.T, target func(ctx context.Context) (string, error)) *tcpProxy {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	p := &tcpProxy{ln: ln, target: target, ctx: ctx, cancel: cancel, conns: map[net.Conn]struct{}{}}
	p.wg.Go(p.serve)
	t.Cleanup(p.close)
	return p
}

// Addr is the proxy's listening address (host:port).
func (p *tcpProxy) Addr() string { return p.ln.Addr().String() }

func (p *tcpProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return // listener closed
		}
		p.wg.Go(func() { p.forward(c) })
	}
}

// forward dials the current target and copies bytes both ways until either
// side closes; then both are closed.
func (p *tcpProxy) forward(client net.Conn) {
	if !p.track(client) {
		_ = client.Close()
		return
	}
	defer p.untrack(client)

	ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
	addr, err := p.target(ctx)
	var backend net.Conn
	if err == nil {
		var d net.Dialer
		backend, err = d.DialContext(ctx, "tcp", addr)
	}
	cancel()
	if err != nil {
		_ = client.Close()
		return
	}
	if !p.track(backend) {
		_ = backend.Close()
		_ = client.Close()
		return
	}
	defer p.untrack(backend)

	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			_ = client.Close()
			_ = backend.Close()
		})
	}
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = io.Copy(backend, client); closeBoth() })
	wg.Go(func() { _, _ = io.Copy(client, backend); closeBoth() })
	wg.Wait()
}

// track registers c so close can interrupt it; it reports false once the
// proxy is closing.
func (p *tcpProxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conns == nil {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *tcpProxy) untrack(c net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.conns, c)
}

// close stops accepting, closes every open connection and waits for the
// forwarding goroutines.
func (p *tcpProxy) close() {
	p.cancel()
	_ = p.ln.Close()
	p.mu.Lock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
	p.mu.Unlock()
	p.wg.Wait()
}

// echoServer answers every line it reads with the same line and counts the
// connections it accepted.
func echoServer(t *testing.T) (net.Listener, *atomic.Int32) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			wg.Go(func() {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			})
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return ln, &accepted
}

// roundTrip dials addr, sends msg and returns the echoed line.
func roundTrip(t *testing.T, addr, msg string) (string, error) {
	t.Helper()
	var d net.Dialer
	c, err := d.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return "", err
	}
	if _, err := io.WriteString(c, msg+"\n"); err != nil {
		return "", err
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return "", err
	}
	return line[:len(line)-1], nil
}

// The proxy forwards to the target current at connect time: switching the
// target moves new connections to the new backend, and a failing target
// closes the client connection instead of hanging.
func TestTCPProxyFollowsTarget(t *testing.T) {
	t.Parallel()
	a, aConns := echoServer(t)
	b, bConns := echoServer(t)

	var (
		mu      sync.Mutex
		current = a.Addr().String()
		fail    error
	)
	setTarget := func(addr string, err error) {
		mu.Lock()
		defer mu.Unlock()
		current, fail = addr, err
	}
	p := newTCPProxy(t, func(context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return current, fail
	})

	steps := []struct {
		name      string
		addr      string
		err       error
		wantErr   bool
		wantConns [2]int32 // connections accepted by a and b after the step
	}{
		{name: "first target", addr: a.Addr().String(), wantConns: [2]int32{1, 0}},
		{name: "target unavailable", err: errors.New("container stopped"), wantErr: true, wantConns: [2]int32{1, 0}},
		{name: "new target", addr: b.Addr().String(), wantConns: [2]int32{1, 1}},
	}
	for _, s := range steps {
		setTarget(s.addr, s.err)
		got, err := roundTrip(t, p.Addr(), s.name)
		switch {
		case s.wantErr && err == nil:
			t.Errorf("%s: round trip = %q, want an error", s.name, got)
		case !s.wantErr && err != nil:
			t.Errorf("%s: round trip: %v", s.name, err)
		case !s.wantErr && got != s.name:
			t.Errorf("%s: echoed %q", s.name, got)
		}
		if n := [2]int32{aConns.Load(), bConns.Load()}; n != s.wantConns {
			t.Errorf("%s: backend connections = %v, want %v", s.name, n, s.wantConns)
		}
	}
}

// Closing the backend closes the client side too, so a client sees a dead
// connection when the database goes away.
func TestTCPProxyClosesClientWhenBackendCloses(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	p := newTCPProxy(t, func(context.Context) (string, error) { return ln.Addr().String(), nil })
	var d net.Dialer
	c, err := d.DialContext(t.Context(), "tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	select {
	case backend := <-accepted:
		_ = backend.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("proxy never dialed the backend")
	}
	if err := c.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("client read = %v, want EOF after the backend closed", err)
	}
}
