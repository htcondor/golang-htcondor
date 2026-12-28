//go:build unix

package sandbox

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A FIFO where an output file should be must not stall the read waiting
// for a writer.
func TestOutputSandboxSkipsAFIFO(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	_ = ad.Set("TransferOutput", "pipe,out.txt")
	if err := syscall.Mkfifo(filepath.Join(iwd, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	writeFiles(t, iwd, map[string]string{"out.txt": "out"})

	done := make(chan map[string]tarFileInfo, 1)
	go func() { done <- outputTar(t, ad) }()
	select {
	case got := <-done:
		wantEntries(t, got, map[string]string{"out.txt": "out"})
	case <-time.After(10 * time.Second):
		t.Fatal("reading the output sandbox blocked on a FIFO")
	}
}
