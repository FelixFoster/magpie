package netproxy

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Only the first connection loses its path. Once armed it either swallows
// writes (as a tunnel can) or holds one until released or closed.
type quietPath struct {
	net.Conn
	armed   atomic.Bool
	drop    bool
	writing chan struct{}
	resume  chan struct{}
	release func()
}

func (c *quietPath) Write(b []byte) (int, error) {
	if c.armed.Load() {
		select {
		case c.writing <- struct{}{}:
		default:
		}
		if c.drop {
			return len(b), nil
		}
		<-c.resume
	}
	return c.Conn.Write(b)
}

func (c *quietPath) Close() error {
	err := c.Conn.Close()
	c.release()
	return err
}

func warmQuietPath(t *testing.T, drop bool) (*quietPath, *http.Transport, string, string) {
	t.Helper()
	srv, _ := slowH2(t, 0)
	tr := calmTransport(t)
	path := &quietPath{drop: drop, writing: make(chan struct{}, 1), resume: make(chan struct{})}
	path.release = sync.OnceFunc(func() { close(path.resume) })
	t.Cleanup(path.release)
	var dialed atomic.Bool
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := new(net.Dialer).DialContext(ctx, network, addr)
		if err != nil || dialed.Swap(true) {
			return c, err
		}
		path.Conn = c
		return path, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	proto, warm, err := calmAskOn(tr, ctx, srv.URL)
	if err != nil || proto != "HTTP/2.0" || warm == "" {
		t.Fatalf("warming the first connection: %q, %q, %v", proto, warm, err)
	}
	path.armed.Store(true)
	return path, tr, srv.URL, warm
}

// A request every few seconds used to start the silent connection's 10s
// over each time. Even retries after the 10s + 10s budget took that path.
func TestCalmRequestsCannotPostponeThePing(t *testing.T) {
	scalePings(t, 250*time.Millisecond, 250*time.Millisecond, time.Minute)
	path, tr, url, warm := warmQuietPath(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		one, stop := context.WithTimeout(ctx, 50*time.Millisecond)
		_, conn, err := calmAskOn(tr, one, url)
		stop()
		if err == nil {
			if conn == warm {
				t.Fatal("the silent connection answered")
			}
			select {
			case <-path.resume: // the broken connection was closed
			case <-ctx.Done():
				t.Fatal("the pool moved on but never closed the silent connection")
			}
			return
		}
	}
	t.Fatal("requests kept taking the silent connection long past the health check")
}

// A slow but healthy ping mustn't hold up a new turn, or retire a
// connection a long-running reply can still finish on.
func TestCalmBypassesThePingUntilItAnswers(t *testing.T) {
	scalePings(t, 250*time.Millisecond, 5*time.Second, time.Minute)
	path, tr, url, warm := warmQuietPath(t, false)
	defer path.release()
	select {
	case <-path.writing: // no other request: the write is the health ping
	case <-time.After(5 * time.Second):
		t.Fatal("no ping on the quiet connection")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	var got string
	var err error
	go func() {
		_, got, err = calmAskOn(tr, ctx, url)
		close(done)
	}()
	select {
	case <-done:
		if err != nil || got == warm {
			t.Fatalf("request during ping on %q, %v; want a new connection", got, err)
		}
	case <-ctx.Done():
		t.Fatal("the unanswered ping held up the next request")
	}
	path.release()
	waitFor(t, func() bool {
		_, conn, err := calmAskOn(tr, ctx, url)
		return err == nil && conn == warm
	}, "the original connection to be used again after the ping answered")
}

// A vendor thinking before its first byte answers pings. Don't put the
// next request there to start another short check and run up ping strikes.
func TestCalmSharesAgainAfterTheFirstReplyFrame(t *testing.T) {
	const after = 100 * time.Millisecond
	scalePings(t, after, time.Second, time.Minute)
	started := make(chan string, 1)
	reply := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/think" {
			started <- r.RemoteAddr
			select {
			case <-reply:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("X-Conn", r.RemoteAddr)
		w.WriteHeader(http.StatusOK)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	tr := calmTransport(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := calmAsk(tr, ctx, srv.URL+"/think")
		done <- err
	}()
	var first string
	select {
	case first = <-started:
	case err := <-done:
		t.Fatalf("request ended before the vendor began thinking: %v", err)
	}
	time.Sleep(4 * after) // well past the first ping and its answer
	if _, conn, err := calmAskOn(tr, ctx, srv.URL); err != nil || conn == first {
		t.Errorf("request before the first reply on %q, %v; want a connection other than %q", conn, err, first)
	}
	close(reply)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, conn, err := calmAskOn(tr, ctx, srv.URL); err != nil || conn != first {
		t.Errorf("request after the first reply on %q, %v; want %q", conn, err, first)
	}
}

// x/net's ClientConn.State waits for a write in progress. A watcher
// waiting for it cannot even start the ping that would end the wait.
func TestCalmAStuckWriteCannotStopTheWatch(t *testing.T) {
	scalePings(t, 250*time.Millisecond, 250*time.Millisecond, time.Minute)
	path, tr, url, _ := warmQuietPath(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		calmAsk(tr, ctx, url)
	}()
	defer func() { path.release(); <-done }()
	select {
	case <-path.resume:
	case <-ctx.Done():
		t.Fatal("the stuck write stopped the health check")
	}
	if _, err := calmAsk(tr, ctx, url); err != nil {
		t.Fatalf("next request: %v", err)
	}
}
