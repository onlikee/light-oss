package handler_test

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"light-oss/backend/internal/config"
)

// Preserve the real HTTP/1.1 transport. Only shorten its write deadline so a
// client that never reads can exercise the production timeout in milliseconds.
type archiveDeadlineListener struct {
	net.Listener
	armed    chan time.Duration
	proceed  chan struct{}
	first    sync.Once
	timedOut atomic.Bool
	cleared  atomic.Bool
}

func (l *archiveDeadlineListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if err := conn.(*net.TCPConn).SetWriteBuffer(4096); err != nil {
		conn.Close()
		return nil, err
	}
	return &archiveDeadlineConn{Conn: conn, listener: l}, nil
}

type archiveDeadlineConn struct {
	net.Conn
	listener *archiveDeadlineListener
}

func (c *archiveDeadlineConn) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		c.listener.first.Do(func() {
			c.listener.armed <- time.Until(deadline)
			<-c.listener.proceed
		})
		deadline = time.Now().Add(150 * time.Millisecond)
	} else if c.listener.timedOut.Load() {
		c.listener.cleared.Store(true)
	}
	return c.Conn.SetWriteDeadline(deadline)
}

func (c *archiveDeadlineConn) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		c.listener.timedOut.Store(true)
	}
	return n, err
}

func TestArchiveBlockedSocketReleasesCapacity(t *testing.T) {
	const endpoint = "/api/v1/buckets/archive-bucket/folders/archive?path=docs/"
	data := make([]byte, 2<<20)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	router := newTestRouterWithConfig(t, int64(len(data)), func(cfg *config.Config) {
		cfg.Archive.MaxEntries, cfg.Archive.MaxOpenFiles = 1, 1
	})
	createBucket(t, router, "archive-bucket")
	uploadObject(t, router, "/api/v1/buckets/archive-bucket/objects/docs/file", string(data), "private")
	finished := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		router.ServeHTTP(w, r)
	}))
	listener := &archiveDeadlineListener{Listener: server.Listener, armed: make(chan time.Duration, 1), proceed: make(chan struct{})}
	server.Listener = listener
	server.Start()
	defer server.Close()
	allowWrite := sync.OnceFunc(func() { close(listener.proceed) })
	defer allowWrite()

	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.(*net.TCPConn).SetReadBuffer(4096); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer dev-token\r\n\r\n", endpoint); err != nil {
		t.Fatal(err)
	}
	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, endpoint, nil)
		req.Header.Set("Authorization", "Bearer dev-token")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	select {
	case deadline := <-listener.armed:
		if deadline <= 0 || deadline > time.Minute {
			t.Fatalf("unexpected archive write deadline %v", deadline)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("archive deadline did not reach the socket through Gin and the request logger")
	}
	if rec := request(); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("parallel archive admitted before timeout (status %d)", rec.Code)
	}
	allowWrite()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled response retained archive resources")
	}
	if !listener.timedOut.Load() || !listener.cleared.Load() {
		t.Fatal("expected a real socket write timeout and reset of the deadline")
	}
	if rec := request(); rec.Code != http.StatusOK {
		t.Fatalf("archive slot not released after timeout (status %d)", rec.Code)
	}
}
