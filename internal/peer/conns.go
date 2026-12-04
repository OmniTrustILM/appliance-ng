package peer

import (
	"net"
	"net/http"
	"net/netip"
	"sync"
)

// Connections are the open connections to the peer listener by the address of the peer, so that the kept-alive
// connections of a node that leaves the cluster are closed at once rather than once they go idle.
type Connections struct {
	mu    sync.Mutex
	conns map[net.Conn]netip.Addr
}

// NewConnections returns an empty set of connections.
func NewConnections() *Connections {
	return &Connections{conns: map[net.Conn]netip.Addr{}}
}

// Track is the peer listener's http.Server.ConnState: it adds a new connection and forgets a closed one.
func (c *Connections) Track(conn net.Conn, state http.ConnState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch state {
	case http.StateNew:
		c.conns[conn] = remoteAddr(conn)
	case http.StateClosed, http.StateHijacked:
		delete(c.conns, conn)
	}
}

// Close closes the connections from addr and returns how many it closed.
func (c *Connections) Close(addr netip.Addr) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	closed := 0
	for conn, from := range c.conns {
		if from == addr.Unmap() {
			_ = conn.Close()
			delete(c.conns, conn)
			closed++
		}
	}
	return closed
}

// CloseIdleConnections closes the connections to the other managers that are not in use.
func (c *FileClient) CloseIdleConnections() {
	c.client.CloseIdleConnections()
}
