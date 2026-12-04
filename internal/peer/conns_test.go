package peer

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

// TestCloseConnectionsOfALeavingNode: the kept-alive connection of a peer is closed once its node leaves; a closed
// connection is forgotten.
func TestCloseConnectionsOfALeavingNode(t *testing.T) {
	conns := NewConnections()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	srv.Config.ConnState = conns.Track
	srv.Start()
	t.Cleanup(srv.Close)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: peer\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 512)
	if _, err := conn.Read(buf); err != nil {
		t.Fatalf("no answer: %v", err)
	}

	if n := conns.Close(netip.MustParseAddr("192.0.2.1")); n != 0 {
		t.Errorf("closed %d connections of another address", n)
	}
	if n := conns.Close(netip.MustParseAddr("127.0.0.1")); n != 1 {
		t.Fatalf("closed %d connections, want the kept-alive one", n)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(buf); err == nil {
		t.Error("the kept-alive connection still answers")
	}

	conns.Track(conn, http.StateNew)
	conns.Track(conn, http.StateClosed)
	if n := conns.Close(netip.MustParseAddr("127.0.0.1")); n != 0 {
		t.Errorf("closed %d connections that were closed before", n)
	}
	NewFileClient(NewIdentity(nil, nil, "ilm")).CloseIdleConnections()
}
