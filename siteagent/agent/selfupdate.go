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

// Self-update (design_notes/SITE_AGENT.md, "Self-update"): an agent
// older than the server's minimum version downloads its platform's
// build from the server's manifest, checks it, puts it in place of its
// own executable and runs it with the same arguments.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// updateRetry is how long an agent that could not update waits before
// it tries again: a download that failed may work later, and an
// operator may add the missing build.
const updateRetry = 30 * time.Minute

// RestartError ends Run when the agent has put a new build in place of
// its executable: the caller runs it (Restart).
type RestartError struct {
	// Path is the executable, now the new build.
	Path string
	// Version is the new build's.
	Version string
	// SessionID is the session the new process continues.
	SessionID string
}

func (e *RestartError) Error() string {
	return fmt.Sprintf("updated to version %s at %s; restarting", e.Version, e.Path)
}

// selfPlatform is the build this agent asks for.
func selfPlatform() string { return runtime.GOOS + "-" + runtime.GOARCH }

// executablePath is the running executable, with symlinks resolved, so
// the new build replaces the file and not a link to it.
func executablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// selfUpdate downloads the build for platform and puts it in place of
// the executable at exe. It returns the new build's version.
func selfUpdate(ctx context.Context, cl *siteagent.Client, exe, platform, minimum string) (string, error) {
	m, err := cl.Manifest(ctx)
	if err != nil {
		return "", fmt.Errorf("reading the server's agent builds: %w", err)
	}
	var build *siteagent.Build
	have := make([]string, 0, len(m.Builds))
	for i := range m.Builds {
		have = append(have, m.Builds[i].Platform)
		if m.Builds[i].Platform == platform {
			build = &m.Builds[i]
		}
	}
	if build == nil {
		return "", fmt.Errorf("the server has no agent build for %s (it has: %s); ask its administrator for one",
			platform, strings.Join(have, ", "))
	}
	if !siteagent.VersionAtLeast(build.Version, minimum) {
		return "", fmt.Errorf("the server's build for %s is version %s, older than the %s it requires; tell its administrator",
			platform, build.Version, minimum)
	}
	if build.Size <= 0 || !sha256Pattern.MatchString(build.SHA256) {
		return "", fmt.Errorf("the server's manifest entry for %s has no size or SHA-256", platform)
	}

	dir := filepath.Dir(exe)
	tmp, err := os.CreateTemp(dir, ".htcondor-site-agent.update-*")
	if err != nil {
		return "", fmt.Errorf("cannot write the new build next to %s: %w", exe, err)
	}
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	body, err := cl.DownloadBuild(ctx, platform)
	if err != nil {
		return "", fmt.Errorf("downloading the %s build: %w", platform, err)
	}
	defer func() { _ = body.Close() }()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(body, build.Size+1))
	if err != nil {
		return "", fmt.Errorf("downloading the %s build: %w", platform, err)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); n != build.Size || sum != build.SHA256 {
		return "", fmt.Errorf("the downloaded build does not match the manifest (%d bytes with SHA-256 %s; expected %d with %s)",
			n, sum, build.Size, build.SHA256)
	}
	if err := tmp.Chmod(0o755); err != nil {
		return "", fmt.Errorf("making the new build executable: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return "", fmt.Errorf("writing the new build: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("writing the new build: %w", err)
	}
	if err := os.Rename(tmp.Name(), exe); err != nil {
		_ = os.Remove(tmp.Name())
		done = true
		return "", fmt.Errorf("putting the new build in place of %s: %w", exe, err)
	}
	done = true
	return build.Version, nil
}

// execFunc replaces the process with path, as syscall.Exec does.
type execFunc func(path string, argv, env []string) error

// Restart runs the new build after Run returned re: the same arguments,
// the same environment, and the session handed over so the new process
// does not find its cluster held by its own old session. It returns
// only if the exec fails.
func Restart(re *RestartError, exec execFunc) error {
	if exec == nil {
		exec = execSelf
	}
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, sessionIDEnv+"=") {
			env = append(env, kv)
		}
	}
	if re.SessionID != "" {
		env = append(env, SessionIDEnv(re.SessionID))
	}
	argv := append([]string(nil), os.Args...)
	if err := exec(re.Path, argv, env); err != nil {
		return fmt.Errorf("running the new build %s: %w", re.Path, err)
	}
	return nil
}

// updateError trims an update failure to what a session request
// carries: printable, at most MaxUpdateErrorBytes.
func updateError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, err.Error())
	if len(msg) > siteagent.MaxUpdateErrorBytes {
		msg = msg[:siteagent.MaxUpdateErrorBytes]
	}
	return msg
}

// errUpdateSettled ends a session that was waiting for an update when
// the server's minimum no longer needs one; the agent reconnects and
// works.
var errUpdateSettled = errors.New("the server no longer needs a newer agent")
