package checker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sergeosn/upwatch/internal/clock"
	"github.com/sergeosn/upwatch/internal/domain"
	"github.com/sergeosn/upwatch/internal/urlguard"
)

const testUserAgent = "upwatch/test"

var testCheckedAt = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

func newTestChecker(t *testing.T) *HTTPChecker {
	t.Helper()
	return New(Config{
		UserAgent:    testUserAgent,
		MaxRedirects: 5,
		MaxBodyBytes: 1 << 20,
		Clock:        clock.NewFake(testCheckedAt),
	})
}

func target(url string, timeout time.Duration) Target {
	return Target{SiteID: 42, URL: url, Timeout: timeout}
}

// mustCheck runs a check that is expected to return a nil error.
func mustCheck(t *testing.T, c *HTTPChecker, tg Target) domain.CheckResult {
	t.Helper()
	res, err := c.Check(context.Background(), tg)
	if err != nil {
		t.Fatalf("Check returned error %v, want nil", err)
	}
	if res.SiteID != tg.SiteID {
		t.Errorf("SiteID = %d, want %d", res.SiteID, tg.SiteID)
	}
	if !res.CheckedAt.Equal(testCheckedAt) {
		t.Errorf("CheckedAt = %v, want %v", res.CheckedAt, testCheckedAt)
	}
	if res.Attempts != 1 {
		t.Errorf("Attempts = %d, want 1", res.Attempts)
	}
	return res
}

// rawServer starts a TCP listener whose connections are handled by fn after
// the request bytes have been read up to the blank line.
func rawServer(t *testing.T, fn func(net.Conn)) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				buf := make([]byte, 4096)
				var req []byte
				for !strings.Contains(string(req), "\r\n\r\n") {
					n, err := conn.Read(buf)
					if err != nil {
						return
					}
					req = append(req, buf[:n]...)
				}
				fn(conn)
			}()
		}
	}()
	return "http://" + ln.Addr().String() + "/"
}

// TestCheckRequest covers FR-11 AC1.
func TestCheckRequest(t *testing.T) {
	t.Parallel()

	var (
		newConns atomic.Int32
		calls    atomic.Int32
		cookies  atomic.Int32
	)
	type seen struct{ method, ua, accept, conn string }
	got := make(chan seen, 2)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Cookie") != "" {
			cookies.Add(1)
		}
		got <- seen{r.Method, r.Header.Get("User-Agent"), r.Header.Get("Accept"), r.Header.Get("Connection")}
		// Plain cookie on purpose: a Secure one would never be sent over HTTP,
		// so it could not reveal a cookie jar.
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc"}) //nolint:gosec // see above
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	c := newTestChecker(t)
	for i := range 2 {
		res := mustCheck(t, c, target(srv.URL+"/health", 5*time.Second))
		if !res.Success || res.StatusCode != http.StatusOK || res.ErrorKind != domain.ErrorKindNone || res.Error != "" {
			t.Fatalf("check %d: result = %+v, want success 200", i+1, res)
		}
		if res.ResponseTime < 0 {
			t.Errorf("check %d: ResponseTime = %v, want measured", i+1, res.ResponseTime)
		}
		s := <-got
		want := seen{http.MethodGet, testUserAgent, "*/*", "close"}
		if s != want {
			t.Errorf("check %d: request = %+v, want %+v", i+1, s, want)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("server calls = %d, want 2", n)
	}
	if n := cookies.Load(); n != 0 {
		t.Errorf("requests with Cookie header = %d, want 0", n)
	}
	if n := newConns.Load(); n != 2 {
		t.Errorf("StateNew connections = %d, want 2", n)
	}
}

// TestCheckIgnoresProxyEnv covers FR-11 AC1a. Not parallel: it uses t.Setenv.
func TestCheckIgnoresProxyEnv(t *testing.T) {
	var proxied, targeted atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxied.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	tgt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targeted.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(tgt.Close)

	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		t.Setenv(k, proxy.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	c := newTestChecker(t)
	// net/http never proxies loopback targets even when the environment asks
	// for it, so also assert that the transport has no proxy function at all.
	if tr, ok := c.client.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatalf("transport proxy func is set, want nil")
	}
	res := mustCheck(t, c, target(tgt.URL, 5*time.Second))
	if !res.Success {
		t.Fatalf("result = %+v, want success", res)
	}
	if n := proxied.Load(); n != 0 {
		t.Errorf("proxy requests = %d, want 0", n)
	}
	if n := targeted.Load(); n != 1 {
		t.Errorf("target requests = %d, want 1", n)
	}
}

// TestCheckRedirects covers FR-11 AC2 and the too_many_redirects stimuli of FR-13.
func TestCheckRedirects(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/a", http.StatusFound)
	})
	mux.HandleFunc("/ftp", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "ftp://x/", http.StatusFound)
	})
	// /hops/N redirects N more times, then answers 200.
	mux.HandleFunc("/hops/{n}", func(w http.ResponseWriter, r *http.Request) {
		var n int
		if _, err := fmt.Sscan(r.PathValue("n"), &n); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if n == 0 {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/hops/%d", n-1), http.StatusMovedPermanently)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	tests := []struct {
		name         string
		path         string
		maxRedirects int
		wantSuccess  bool
		wantKind     domain.ErrorKind
	}{
		{name: "redirect loop", path: "/a", maxRedirects: 5, wantKind: domain.ErrorKindTooManyRedirects},
		{name: "redirect to ftp", path: "/ftp", maxRedirects: 5, wantKind: domain.ErrorKindTooManyRedirects},
		{name: "exactly the limit", path: "/hops/5", maxRedirects: 5, wantSuccess: true},
		{name: "one over the limit", path: "/hops/6", maxRedirects: 5, wantKind: domain.ErrorKindTooManyRedirects},
		{name: "no redirects allowed", path: "/hops/1", maxRedirects: 0, wantKind: domain.ErrorKindTooManyRedirects},
		{name: "no redirects needed", path: "/hops/0", maxRedirects: 0, wantSuccess: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := New(Config{UserAgent: testUserAgent, MaxRedirects: tt.maxRedirects, MaxBodyBytes: 1024, Clock: clock.NewFake(testCheckedAt)})
			res := mustCheck(t, c, target(srv.URL+tt.path, 5*time.Second))
			if res.Success != tt.wantSuccess || res.ErrorKind != tt.wantKind {
				t.Fatalf("result = %+v, want success=%v kind=%q", res, tt.wantSuccess, tt.wantKind)
			}
			if !tt.wantSuccess && (res.Error == "" || res.StatusCode != 0 || res.ResponseTime >= 0) {
				t.Errorf("failed result = %+v, want message, no status code, no response time", res)
			}
		})
	}
}

// connCountingServer starts an httptest server answering 200 whose ConnState
// hook counts every new connection.
func connCountingServer(t *testing.T, h http.Handler) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, &conns
}

func serverPort(t *testing.T, srv *httptest.Server) uint16 {
	t.Helper()
	ap, err := netip.ParseAddrPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return ap.Port()
}

// TestCheckBlockedRedirect is FR-14 AC2: server A redirects to server B, the
// predicate blocks only B's port, so the check fails with blocked_address and
// B never sees a connection.
func TestCheckBlockedRedirect(t *testing.T) {
	t.Parallel()

	b, bConns := connCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	a, aConns := connCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, b.URL+"/", http.StatusFound)
	}))
	bPort := serverPort(t, b)

	c := New(Config{
		UserAgent:    testUserAgent,
		MaxRedirects: 5,
		MaxBodyBytes: 1024,
		Clock:        clock.NewFake(testCheckedAt),
		Blocked:      func(ap netip.AddrPort) bool { return ap.Port() == bPort },
	})
	res := mustCheck(t, c, target(a.URL+"/", 5*time.Second))

	if res.Success || res.ErrorKind != domain.ErrorKindBlockedAddress {
		t.Fatalf("result = %+v, want failed check with %q", res, domain.ErrorKindBlockedAddress)
	}
	if res.StatusCode != 0 || res.ResponseTime >= 0 || res.Error == "" {
		t.Errorf("result = %+v, want message, no status code, no response time", res)
	}
	if n := aConns.Load(); n != 1 {
		t.Errorf("server A connections = %d, want 1", n)
	}
	if n := bConns.Load(); n != 0 {
		t.Errorf("server B connections = %d, want 0 (dial must be refused before connecting)", n)
	}
}

// TestCheckBlockedDirect covers FR-14 AC1 with the NFR-7 table: a check of a
// loopback server fails with blocked_address and makes no TCP connection, while
// a nil predicate allows it.
func TestCheckBlockedDirect(t *testing.T) {
	t.Parallel()

	srv, conns := connCountingServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	guarded := New(Config{
		UserAgent: testUserAgent, MaxRedirects: 5, MaxBodyBytes: 1024,
		Clock: clock.NewFake(testCheckedAt), Blocked: urlguard.IsBlockedAddrPort,
	})
	res := mustCheck(t, guarded, target(srv.URL+"/", 5*time.Second))
	if res.Success || res.ErrorKind != domain.ErrorKindBlockedAddress {
		t.Fatalf("guarded result = %+v, want %q", res, domain.ErrorKindBlockedAddress)
	}
	if !strings.Contains(res.Error, "127.0.0.1") {
		t.Errorf("error %q does not name the refused address", res.Error)
	}
	if n := conns.Load(); n != 0 {
		t.Fatalf("connections = %d, want 0", n)
	}

	res = mustCheck(t, newTestChecker(t), target(srv.URL+"/", 5*time.Second))
	if !res.Success {
		t.Fatalf("unguarded result = %+v, want success", res)
	}
}

// TestCheckStatusCodes covers FR-11 AC3 and the http_status stimulus of FR-13.
func TestCheckStatusCodes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		code        int
		wantSuccess bool
	}{
		{200, true},
		{204, true},
		{304, true},
		{399, true},
		{400, false},
		{404, false},
		{503, false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.code), func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.code)
			}))
			t.Cleanup(srv.Close)

			res := mustCheck(t, newTestChecker(t), target(srv.URL, 5*time.Second))
			if res.StatusCode != tt.code || res.Success != tt.wantSuccess {
				t.Fatalf("result = %+v, want status %d success=%v", res, tt.code, tt.wantSuccess)
			}
			if tt.wantSuccess {
				if res.ErrorKind != domain.ErrorKindNone || res.Error != "" {
					t.Errorf("success result has error %q/%q", res.ErrorKind, res.Error)
				}
				return
			}
			if res.ErrorKind != domain.ErrorKindHTTPStatus {
				t.Errorf("ErrorKind = %q, want http_status", res.ErrorKind)
			}
			if want := fmt.Sprintf("unexpected status %d", tt.code); res.Error != want {
				t.Errorf("Error = %q, want %q", res.Error, want)
			}
			if res.ResponseTime < 0 {
				t.Errorf("ResponseTime = %v, want measured", res.ResponseTime)
			}
		})
	}
}

// TestCheckResponseTime covers FR-11 AC4.
func TestCheckResponseTime(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond): // stimulus: delay headers by 300 ms
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	res := mustCheck(t, newTestChecker(t), target(srv.URL, 5*time.Second))
	if !res.Success {
		t.Fatalf("result = %+v, want success", res)
	}
	if ms := res.ResponseTime.Milliseconds(); ms < 300 || ms >= 1000 {
		t.Errorf("response time = %d ms, want 300 ≤ ms < 1000", ms)
	}
}

// TestCheckBody covers FR-11 AC5.
func TestCheckBody(t *testing.T) {
	t.Parallel()

	endless := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		chunk := []byte(strings.Repeat("x", 32<<10))
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}
	endlessSrv := httptest.NewServer(http.HandlerFunc(endless))
	t.Cleanup(endlessSrv.Close)

	// The server sends 10 of the 1000 announced bytes, then closes.
	truncatedURL := rawServer(t, func(conn net.Conn) {
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n0123456789"))
	})

	tests := []struct {
		name         string
		url          string
		maxBodyBytes int
		timeout      time.Duration
	}{
		{name: "endless body, limit reached", url: endlessSrv.URL, maxBodyBytes: 1 << 20, timeout: 5 * time.Second},
		{name: "endless body, deadline reached first", url: endlessSrv.URL, maxBodyBytes: 10 << 30, timeout: time.Second},
		{name: "zero body limit", url: endlessSrv.URL, maxBodyBytes: 0, timeout: 5 * time.Second},
		{name: "connection closed mid-body", url: truncatedURL, maxBodyBytes: 1 << 20, timeout: 5 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := New(Config{UserAgent: testUserAgent, MaxRedirects: 5, MaxBodyBytes: tt.maxBodyBytes, Clock: clock.NewFake(testCheckedAt)})
			start := time.Now()
			res := mustCheck(t, c, target(tt.url, tt.timeout))
			elapsed := time.Since(start)
			if !res.Success || res.StatusCode != http.StatusOK || res.ErrorKind != domain.ErrorKindNone {
				t.Fatalf("result = %+v, want success 200", res)
			}
			if elapsed > tt.timeout+500*time.Millisecond {
				t.Errorf("check took %v, want within timeout %v", elapsed, tt.timeout)
			}
		})
	}
}

// TestCheckErrorKinds covers FR-13 AC1 (except blocked_address), FR-11 AC6 and AC7.
func TestCheckErrorKinds(t *testing.T) {
	t.Parallel()

	// timeout: target sleeps 2 s, timeout = 1 s.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(slow.Close)

	// connection: port of a closed listener.
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedURL := "http://" + ln.Addr().String() + "/"
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	// connection: server that hijacks and closes the connection.
	hijack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijacking not supported", http.StatusInternalServerError)
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(hijack.Close)

	// tls: self-signed certificate, verified against the system roots.
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	tlsSrv.Config.ErrorLog = log.New(io.Discard, "", 0) // the expected handshake failure
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)

	// http_status: 503.
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(unavailable.Close)

	// other: garbage instead of a status line.
	garbageURL := rawServer(t, func(conn net.Conn) {
		_, _ = conn.Write([]byte("garbage\r\n\r\n"))
	})

	tests := []struct {
		name       string
		url        string
		timeout    time.Duration
		wantKind   domain.ErrorKind
		wantStatus int
	}{
		{name: "timeout", url: slow.URL, timeout: time.Second, wantKind: domain.ErrorKindTimeout},
		{name: "dns", url: "http://nonexistent.invalid/", timeout: 5 * time.Second, wantKind: domain.ErrorKindDNS},
		{name: "connection refused", url: closedURL, timeout: 5 * time.Second, wantKind: domain.ErrorKindConnection},
		{name: "connection closed before headers", url: hijack.URL, timeout: 5 * time.Second, wantKind: domain.ErrorKindConnection},
		{name: "tls", url: tlsSrv.URL, timeout: 5 * time.Second, wantKind: domain.ErrorKindTLS},
		{name: "http_status", url: unavailable.URL, timeout: 5 * time.Second, wantKind: domain.ErrorKindHTTPStatus, wantStatus: 503},
		{name: "other", url: garbageURL, timeout: 5 * time.Second, wantKind: domain.ErrorKindOther},
		{name: "invalid url", url: "http://bad host/", timeout: 5 * time.Second, wantKind: domain.ErrorKindOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			res := mustCheck(t, newTestChecker(t), target(tt.url, tt.timeout))
			if res.Success || res.ErrorKind != tt.wantKind {
				t.Fatalf("result = %+v, want failed check with kind %q", res, tt.wantKind)
			}
			if res.StatusCode != tt.wantStatus {
				t.Errorf("StatusCode = %d, want %d", res.StatusCode, tt.wantStatus)
			}
			if res.Error == "" || len(res.Error) > maxErrorBytes {
				t.Errorf("Error = %q, want non-empty message ≤ %d bytes", res.Error, maxErrorBytes)
			}
			if tt.wantStatus == 0 && res.ResponseTime >= 0 {
				t.Errorf("ResponseTime = %v, want not measured", res.ResponseTime)
			}
			if elapsed := time.Since(start); elapsed > tt.timeout+500*time.Millisecond {
				t.Errorf("check took %v, want within the attempt timeout %v", elapsed, tt.timeout)
			}
		})
	}
}

// TestCheckParentCancelled covers FR-33 AC3 (checker side) and PLAN R-2.
func TestCheckParentCancelled(t *testing.T) {
	t.Parallel()

	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	t.Run("cancelled during the attempt", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-started
			cancel()
		}()
		_, err := newTestChecker(t).Check(ctx, target(srv.URL, 30*time.Second))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Check error = %v, want context.Canceled", err)
		}
	})

	t.Run("cancelled before the attempt", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := newTestChecker(t).Check(ctx, target(srv.URL, 30*time.Second))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Check error = %v, want context.Canceled", err)
		}
	})
}

func TestNewDefaultsClock(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	before := time.Now().UTC().Truncate(time.Microsecond)
	res, err := New(Config{UserAgent: testUserAgent, MaxBodyBytes: -1}).Check(context.Background(), target(srv.URL, 5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if res.CheckedAt.Location() != time.UTC || res.CheckedAt.Before(before) {
		t.Errorf("CheckedAt = %v, want UTC time not before %v", res.CheckedAt, before)
	}
	if !res.Success {
		t.Errorf("result = %+v, want success", res)
	}
}
