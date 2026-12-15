package logship

import (
	"errors"
	"time"
)

// States of a log destination.
const (
	StatePending    = "pending"
	StateDelivering = "delivering"
	StateFailing    = "failing"
)

// ErrCollectorNotReady refuses a test record while the collector on this node does not accept records.
var ErrCollectorNotReady = errors.New("the log collector on this node does not accept records yet")

// Status is how forwarding to a destination goes, over all nodes.
type Status struct {
	State         string
	LastDelivered time.Time
	// Dropped counts the records dropped because a buffer was full.
	Dropped int64
	// QueuedBytes is what waits in the buffers.
	QueuedBytes    int64
	Error          string
	Nodes          int
	NodesReporting int
	TestSent       time.Time
	TestDelivered  bool
}
