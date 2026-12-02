package brisedb

import "testing"

func TestReplicationQueueDisconnectsAtByteLimit(t *testing.T) {
	rm := newReplicationManager()
	ch := make(chan []byte, 4)
	stale := rm.RegisterWithByteLimit(ch, 5)

	rm.fanout([]byte("123"))
	rm.fanout([]byte("456"))
	select {
	case <-stale:
	default:
		t.Fatal("replica was not marked stale after exceeding byte limit")
	}
	if rm.count() != 0 {
		t.Fatal("stale replica remains registered")
	}
	if len(ch) != 1 {
		t.Fatalf("queued records = %d, want 1", len(ch))
	}
}

func TestReplicationQueueCountsInFlightUntilRelease(t *testing.T) {
	rm := newReplicationManager()
	ch := make(chan []byte, 4)
	stale := rm.RegisterWithByteLimit(ch, 5)

	rm.fanout([]byte("123"))
	entry := <-ch
	rm.fanout([]byte("45"))
	select {
	case <-stale:
		t.Fatal("replica became stale at its byte limit")
	default:
	}
	rm.Release(ch, len(entry))
	rm.fanout([]byte("678"))
	select {
	case <-stale:
		t.Fatal("released bytes still count against the limit")
	default:
	}
	if len(ch) != 2 {
		t.Fatalf("queued records = %d, want 2", len(ch))
	}
}

func TestReplicationQueueAllowsOneOversizedRecord(t *testing.T) {
	rm := newReplicationManager()
	ch := make(chan []byte, 4)
	stale := rm.RegisterWithByteLimit(ch, 3)

	rm.fanout([]byte("12345"))
	select {
	case <-stale:
		t.Fatal("first oversized record marked replica stale")
	default:
	}
	entry := <-ch
	if string(entry) != "12345" {
		t.Fatalf("received %q, want oversized record", entry)
	}
	// Removing the record from the channel does not release its in-flight bytes.
	rm.fanout([]byte("x"))
	select {
	case <-stale:
	default:
		t.Fatal("replica was not marked stale with an oversized record in flight")
	}
}

func TestReplicationQueueAllowsOversizedRecordAfterRelease(t *testing.T) {
	rm := newReplicationManager()
	ch := make(chan []byte, 4)
	stale := rm.RegisterWithByteLimit(ch, 3)

	rm.fanout([]byte("12"))
	entry := <-ch
	rm.Release(ch, len(entry))
	rm.fanout([]byte("12345"))
	select {
	case <-stale:
		t.Fatal("oversized record was rejected after prior record was released")
	default:
	}
	if got := <-ch; string(got) != "12345" {
		t.Fatalf("received %q, want oversized record", got)
	}
}
