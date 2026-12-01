package brisedb

import "testing"

func TestTransactionNestingLimit(t *testing.T) {
	db, session, cleanup := setupTestDB(t)
	defer cleanup()

	for depth := 0; depth < MaxTransactionDepth; depth++ {
		if err := session.TryBeginTransaction(); err != nil {
			t.Fatalf("begin at depth %d: %v", depth, err)
		}
	}
	top := session.transactions.Peek()
	if err := session.TryBeginTransaction(); err == nil {
		t.Fatal("expected nesting limit error")
	}
	if session.transactions.size != MaxTransactionDepth || session.transactions.Peek() != top {
		t.Fatal("rejected begin changed the transaction stack")
	}

	other := db.NewSession()
	if err := other.TryBeginTransaction(); err != nil {
		t.Fatalf("begin in another session: %v", err)
	}

	if err := session.RollbackTransaction(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if err := session.TryBeginTransaction(); err != nil {
		t.Fatalf("begin after rollback: %v", err)
	}
	if err := session.CommitTransaction(); err != nil {
		t.Fatalf("nested commit: %v", err)
	}
	if err := session.TryBeginTransaction(); err != nil {
		t.Fatalf("begin after nested commit: %v", err)
	}
}
