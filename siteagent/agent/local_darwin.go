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

package agent

import "golang.org/x/sys/unix"

// sysctlStart is a process's start time in microseconds, from the
// kernel's process table: macOS has no /proc. Telling a job's process
// from a later one given its pid depends on it.
func sysctlStart(pid int) (uint64, bool) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp == nil || int(kp.Proc.P_pid) != pid {
		return 0, false
	}
	t := kp.Proc.P_starttime
	if t.Sec <= 0 {
		return 0, false
	}
	return uint64(t.Sec)*1_000_000 + uint64(t.Usec), true //nolint:gosec // positive, checked above
}
