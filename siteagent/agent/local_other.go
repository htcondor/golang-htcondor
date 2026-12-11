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

//go:build !unix

package agent

import (
	"errors"
	"syscall"
)

// hostProcs: the local batch system runs jobs only on Unix.
type hostProcs struct{}

var errLocalUnsupported = errors.New("the local batch system runs jobs only on Linux and other Unix hosts")

func (hostProcs) start(string, []string) (int, int, uint64, error) {
	return 0, 0, 0, errLocalUnsupported
}
func (hostProcs) alive(int, uint64) bool           { return false }
func (hostProcs) signal(int, syscall.Signal) error { return errLocalUnsupported }
func (hostProcs) rss(int) int64                    { return 0 }
