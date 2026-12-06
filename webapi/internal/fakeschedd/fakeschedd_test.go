package fakeschedd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
)

// A job query's reply is written after the handler lets go of the queue,
// while a spool handler finishing for the same job releases it, deleting
// HoldReasonCode. The reply must be the ad as it stood when the query
// matched it: written from the live ad, an attribute deleted between the
// count and the expressions left the client one expression short
// ("failed to parse expression 68 (expected 69 ...)").
func TestJobQueryRepliesAreNotTornByQueueChanges(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "POOL")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	if err := os.WriteFile(keyFile, key, 0o600); err != nil {
		t.Fatal(err)
	}
	f := Start(t, keyFile, "test.domain")
	ad := JobAd(1, 0, "alice", 5)
	for i := range 64 {
		ad.InsertAttr(fmt.Sprintf("Pad%02d", i), int64(i))
	}
	ad.InsertAttr("HoldReasonCode", 16)
	f.AddJobs(ad)

	now := time.Now().Unix()
	tok, err := security.GenerateJWT(filepath.Dir(keyFile), filepath.Base(keyFile), "alice@test.domain", "test.domain", now, now+600, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := htcondor.WithSecurityConfig(context.Background(), &security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthToken},
		Authentication: security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityOptional,
		Integrity:      security.SecurityOptional,
		Token:          tok,
		SessionCache:   security.NewSessionCache(),
	})
	schedd := htcondor.NewSchedd("fake", f.Addr())

	// Hold and release the job, as a launch's spool does, until the
	// queries are done.
	done := make(chan struct{})
	churned := make(chan struct{})
	go func() {
		defer close(churned)
		for {
			select {
			case <-done:
				return
			default:
			}
			f.mu.Lock()
			ad.InsertAttr("JobStatus", 5)
			ad.InsertAttr("HoldReasonCode", 16)
			f.releaseSpooled([]string{"1.0"})
			f.mu.Unlock()
		}
	}()
	defer func() { close(done); <-churned }()

	for i := range 100 {
		ads, _, err := schedd.QueryWithOptions(ctx, "true", &htcondor.QueryOptions{Projection: []string{"*"}})
		if err != nil {
			t.Fatalf("query %d: %v", i, err)
		}
		if len(ads) != 1 {
			t.Fatalf("query %d: %d ads, want 1", i, len(ads))
		}
	}
}
