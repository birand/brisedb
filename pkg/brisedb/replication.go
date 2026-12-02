package brisedb

import "sync"

// replicationManager fans WAL entries out to connected replicas.
// A replica that cannot keep up is removed and signaled to disconnect.
type replicationManager struct {
	mu       sync.Mutex
	replicas map[chan []byte]*replicaQueue
}

type replicaQueue struct {
	stale          chan struct{}
	limit, pending uint64
}

func newReplicationManager() *replicationManager {
	return &replicationManager{replicas: make(map[chan []byte]*replicaQueue)}
}

// Register returns a signal that closes if this replica falls behind.
func (rm *replicationManager) Register(ch chan []byte) <-chan struct{} {
	return rm.RegisterWithByteLimit(ch, 0)
}

// RegisterWithByteLimit counts queued and in-flight bytes until Release.
// Zero keeps the channel capacity as the only limit.
func (rm *replicationManager) RegisterWithByteLimit(ch chan []byte, limit uint64) <-chan struct{} {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	queue := rm.replicas[ch]
	if queue == nil {
		queue = &replicaQueue{stale: make(chan struct{}), limit: limit}
		rm.replicas[ch] = queue
	}
	return queue.stale
}

// Release removes one delivered frame from a replica's pending byte count.
func (rm *replicationManager) Release(ch chan []byte, count int) {
	if count <= 0 {
		return
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if queue := rm.replicas[ch]; queue != nil {
		queue.pending -= min(queue.pending, uint64(count))
	}
}

func (rm *replicationManager) Unregister(ch chan []byte) {
	rm.mu.Lock()
	delete(rm.replicas, ch)
	rm.mu.Unlock()
}

func (rm *replicationManager) fanout(data []byte) {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	size := uint64(len(data))
	for ch, queue := range rm.replicas {
		// One large record is allowed when no other frame is outstanding.
		if queue.limit != 0 && queue.pending != 0 &&
			(queue.pending >= queue.limit || size > queue.limit-queue.pending) {
			delete(rm.replicas, ch)
			close(queue.stale)
			continue
		}
		// Make a copy so each replica gets its own slice.
		buf := make([]byte, len(data))
		copy(buf, data)
		select {
		case ch <- buf:
			if queue.limit != 0 {
				queue.pending += size
			}
		default:
			delete(rm.replicas, ch)
			close(queue.stale)
		}
	}
}

func (rm *replicationManager) count() int {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	return len(rm.replicas)
}
