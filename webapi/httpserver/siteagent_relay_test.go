// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package httpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// By the time a sender has its answer, the transfer is gone: sending
// again is "no transfer", not "someone else is sending". The receiving
// handler's own close comes later, so this calls receive directly.
func TestSiteRelayTransferIsGoneWhenTheSenderIsAnswered(t *testing.T) {
	body := []byte("#!/bin/sh\necho hi\n")
	sum := sha256.Sum256(body)
	var r siteRelay
	tr := &siteTransfer{owner: "alice", input: true, size: int64(len(body)),
		sha256: hex.EncodeToString(sum[:]), expires: time.Now().Add(time.Minute)}
	if err := r.open(tr, 4, 4); err != nil {
		t.Fatal(err)
	}
	received := make(chan error, 1)
	go func() {
		_, err := r.receive(context.Background(), httptest.NewRecorder(), tr)
		received <- err
	}()
	send := func() error {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/", bytes.NewReader(body))
		return r.send(httptest.NewRecorder(), req, tr)
	}
	if err := send(); err != nil {
		t.Fatalf("send: %v", err)
	}
	if err := send(); !errors.Is(err, errRelayNoTransfer) {
		t.Fatalf("sending again: %v, want %v", err, errRelayNoTransfer)
	}
	if err := <-received; err != nil {
		t.Fatalf("receive: %v", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.transfers) != 0 || r.total != 0 || len(r.perOwner) != 0 {
		t.Fatalf("relay still holds %d transfers, total %d, per owner %v", len(r.transfers), r.total, r.perOwner)
	}
}
