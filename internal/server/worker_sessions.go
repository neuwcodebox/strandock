package server

import (
	"errors"
	"sync"

	"github.com/coder/websocket"
	"github.com/neuwcodebox/strandock/internal/protocol"
)

// workerSessionLimiter caps authenticated upgrades independently of HTTP
// response admission. Two leases per Worker allow a reconnect to replace
// a stale socket, while only the newest successful upgrade can poll.
type workerSessionLimiter struct {
	mu        sync.Mutex
	slots     chan struct{}
	perWorker int
	workers   map[string]*workerSession
}
type workerSession struct {
	refs    int // guarded by the limiter mutex
	mu      sync.Mutex
	current *websocket.Conn
}

func newWorkerSessionLimiter(global, perWorker int) *workerSessionLimiter {
	return &workerSessionLimiter{slots: make(chan struct{}, global), perWorker: perWorker, workers: map[string]*workerSession{}}
}

func (l *workerSessionLimiter) acquire(id string) (*workerSession, func(), bool) {
	select {
	case l.slots <- struct{}{}:
	default:
		return nil, nil, false
	}
	l.mu.Lock()
	s := l.workers[id]
	if s == nil {
		s = &workerSession{}
		l.workers[id] = s
	}
	if s.refs >= l.perWorker {
		l.mu.Unlock()
		<-l.slots
		return nil, nil, false
	}
	s.refs++
	l.mu.Unlock()
	return s, func() {
		l.mu.Lock()
		s.refs--
		if s.refs == 0 {
			delete(l.workers, id)
		}
		l.mu.Unlock()
		<-l.slots
	}, true
}

func (s *workerSession) replace(conn *websocket.Conn) {
	s.mu.Lock()
	previous := s.current
	s.current = conn
	s.mu.Unlock()
	if previous != nil && previous != conn {
		_ = previous.CloseNow()
	}
}
func (s *workerSession) remove(conn *websocket.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == conn {
		s.current = nil
	}
}

// Serialize only this Worker's poll with socket replacement: an earlier
// in-flight poll can finish, but cannot commit after the replacement.
func (s *workerSession) poll(conn *websocket.Conn, fn func() (protocol.Reply, error)) (protocol.Reply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != conn {
		return protocol.Reply{}, errors.New("worker connection replaced")
	}
	return fn()
}
