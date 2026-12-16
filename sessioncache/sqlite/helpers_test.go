package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/sessioncache"
)

func openShared(t *testing.T) SharedStore {
	t.Helper()
	ss, err := Open(filepath.Join(t.TempDir(), "sessions.db"), []SigningKey{key("POOL", 1)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	st, ok := ss.(SharedStore)
	if !ok {
		t.Fatal("the store is not a SharedStore")
	}
	return st
}

// numbered returns n session records.
func numbered(n int) []sessioncache.SessionRecord {
	recs := make([]sessioncache.SessionRecord, n)
	for i := range recs {
		recs[i] = sessioncache.SessionRecord{ID: fmt.Sprintf("s%06d", i), KeyData: []byte("k"), Expiration: time.Now().Add(time.Hour)}
	}
	return recs
}

// rows returns how many sessions are stored.
func rows(t *testing.T, st SharedStore) int {
	t.Helper()
	var n int
	if err := st.SharedDB().QueryRowContext(context.Background(), `SELECT count(*) FROM session`).Scan(&n); err != nil {
		t.Error(err)
	}
	return n
}
