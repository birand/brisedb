package storagequota

import (
	"errors"
	"math"
	"sync"
)

var ErrExceeded = errors.New("volume storage quota exceeded")

// Quota accounts for physical bytes and outstanding append reservations.
type Quota struct {
	mu          sync.Mutex
	limit, used uint64
}

func New(limit uint64) *Quota {
	if limit == 0 {
		return nil
	}
	return &Quota{limit: limit}
}

func (q *Quota) AddExisting(size uint64) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.used += min(size, math.MaxUint64-q.used)
	q.mu.Unlock()
}

func (q *Quota) Check(size uint64) error {
	return q.admit(size, false)
}

func (q *Quota) Reserve(size uint64) error {
	return q.admit(size, true)
}

func (q *Quota) admit(size uint64, reserve bool) error {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.used > q.limit || size > q.limit-q.used {
		return ErrExceeded
	}
	if reserve {
		q.used += size
	}
	return nil
}

func (q *Quota) Release(size uint64) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.used -= size
	q.mu.Unlock()
}
