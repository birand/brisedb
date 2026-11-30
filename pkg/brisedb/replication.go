package brisedb

import "sync"

// replicationManager fans WAL entries out to connected replicas.
// A replica that cannot keep up is removed and signaled to disconnect.
type replicationManager struct {
	mu       sync.Mutex
	replicas map[chan []byte]chan struct{}
}

func newReplicationManager() *replicationManager {
	return &replicationManager{replicas: make(map[chan []byte]chan struct{})}
}

// Register returns a signal that closes if this replica falls behind.
func (rm *replicationManager) Register(ch chan []byte) <-chan struct{} {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	stale, ok := rm.replicas[ch]
	if !ok {
		stale = make(chan struct{})
		rm.replicas[ch] = stale
	}
	return stale
}

func (rm *replicationManager) Unregister(ch chan []byte) {
	rm.mu.Lock()
	delete(rm.replicas, ch)
	rm.mu.Unlock()
}

func (rm *replicationManager) fanout(data []byte) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	for ch, stale := range rm.replicas {
		// Make a copy so each replica gets its own slice.
		buf := make([]byte, len(data))
		copy(buf, data)
		select {
		case ch <- buf:
		default:
			delete(rm.replicas, ch)
			close(stale)
		}
	}
}

func (rm *replicationManager) count() int {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	return len(rm.replicas)
}
