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

// stage-in and stage-out: the containers of a job's pod that move its
// files, each with the job's transfer token. stage-in fetches the
// inputs into the job's directory before the job starts; stage-out
// waits for the agent to mark the job ended, lists its outputs to the
// server, and sends the ones the access point asks for, until the pod
// is deleted.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// stager is what both stagers share: the job's directory, its manifest
// and its transfer token.
type stager struct {
	log      *slog.Logger
	jobDir   string
	man      podManifest
	tc       *siteagent.TransferClient
	podInfo  string
	poll     time.Duration
	deadline time.Duration
	// urlClient fetches URL inputs.
	urlClient *http.Client
}

// stageFlags reads a stager's command line.
func stageFlags(cmd string, args []string, stderr io.Writer) (*stager, error) {
	fs := flag.NewFlagSet(commandName+" "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	jobDir := fs.String("job-dir", podJobDir, "the job's directory")
	transferDir := fs.String("transfer-dir", podTransferDir, "where the job's transfer token and manifest are")
	podInfo := fs.String("pod-info", filepath.Join(podInfoDir, podInfoFile), "the pod's annotations (stage-out)")
	timeout := fs.Duration("timeout", 30*time.Minute, "how long stage-in may take")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(*transferDir, secretManifest)) //nolint:gosec // the pod's own Secret volume
	if err != nil {
		return nil, fmt.Errorf("reading the job's manifest: %w", err)
	}
	var man podManifest
	if err := json.Unmarshal(raw, &man); err != nil {
		return nil, fmt.Errorf("reading the job's manifest: %w", err)
	}
	tokenFile := filepath.Join(*transferDir, secretTransferToken)
	return newStager(man, *jobDir, *podInfo, func() (string, error) {
		raw, err := os.ReadFile(tokenFile) //nolint:gosec // the pod's own Secret volume
		return strings.TrimSpace(string(raw)), err
	}, *timeout, slog.New(slog.NewTextHandler(stderr, nil)))
}

func newStager(man podManifest, jobDir, podInfo string, token func() (string, error), deadline time.Duration,
	log *slog.Logger) (*stager, error) {
	if man.Server == "" || !siteagent.ValidJobKey(man.Key) || man.Generation < 1 {
		return nil, errors.New("the job's manifest names no server or job")
	}
	ua := "htcondor-site-agent/" + ReportedVersion()
	return &stager{
		log: log.With("job", man.Key), jobDir: jobDir, man: man, podInfo: podInfo, poll: 2 * time.Second, deadline: deadline,
		tc: &siteagent.TransferClient{BaseURL: man.Server, Token: token, UserAgent: ua,
			HTTPClient: &http.Client{Transport: http.DefaultTransport}},
		urlClient: &http.Client{Transport: http.DefaultTransport},
	}, nil
}

// stageCommand runs stage-in or stage-out until it is done or the pod
// is deleted (SIGTERM).
func stageCommand(cmd string, args []string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return Stage(ctx, cmd, args, stderr)
}

// Stage runs cmd, stage-in or stage-out, with its arguments, until it is
// done or ctx is. A failure is also written to the container's
// termination message, which the agent quotes.
func Stage(ctx context.Context, cmd string, args []string, stderr io.Writer) int {
	s, err := stageFlags(cmd, args, stderr)
	if err != nil {
		return stageFail(stderr, err)
	}
	if cmd == "stage-in" {
		ctx, cancel := context.WithTimeout(ctx, s.deadline)
		defer cancel()
		err = s.stageIn(ctx)
	} else {
		err = s.stageOut(ctx)
	}
	if err != nil && ctx.Err() == nil {
		return stageFail(stderr, err)
	}
	return exitOK
}

func stageFail(stderr io.Writer, err error) int {
	_, _ = fmt.Fprintf(stderr, "%s: %v\n", commandName, err)
	if f, ferr := os.OpenFile(podTerminationLog, os.O_WRONLY|os.O_TRUNC, 0); ferr == nil {
		_, _ = fmt.Fprint(f, err.Error())
		_ = f.Close()
	}
	return exitError
}

// stageIn brings each input into the job's directory, writes the
// wrapper, links the credential, and opens the directory to the job,
// whose image may run as another user.
func (s *stager) stageIn(ctx context.Context) error {
	root, err := os.OpenRoot(s.jobDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	urls := NewURLFetcher(s.urlClient, s.tc.UserAgent, DefaultURLLimits(), nil)
	for i, in := range s.man.Inputs {
		if in.Name == s.man.Credential {
			continue // the credential takes its place
		}
		if in.URL != "" {
			if err := urls.Fetch(ctx, root, i, in); err != nil {
				return err
			}
			s.log.Info("URL input fetched", "input", in.Name)
			continue
		}
		if err := s.fetchInput(ctx, root, i, in); err != nil {
			return err
		}
		s.log.Info("input received", "input", in.Name, "bytes", in.Size)
	}
	if err := writeRootFile(root, siteagent.WrapperName, []byte(s.man.Wrapper), 0o755); err != nil {
		return fmt.Errorf("writing the job's wrapper: %w", err)
	}
	if s.man.Credential != "" {
		_ = root.Remove(s.man.Credential)
		if err := root.Symlink(filepath.Join(podCredentialDir, secretCredential), s.man.Credential); err != nil {
			return fmt.Errorf("linking the job's credential: %w", err)
		}
	}
	return openUp(root)
}

// fetchInput receives one input from the server, asking again while
// the access point is slow to send it.
func (s *stager) fetchInput(ctx context.Context, root *os.Root, n int, in siteagent.InputFile) error {
	bo := backoff{max: 30 * time.Second}
	for attempt := 1; ; attempt++ {
		err := func() error {
			body, size, err := s.tc.FetchInput(ctx, s.man.Key, n)
			if err != nil {
				return err
			}
			defer func() { _ = body.Close() }()
			if size >= 0 && size != in.Size {
				return fmt.Errorf("%w: input %q should be %d bytes, and the server is sending %d", errInputChanged, in.Name, in.Size, size)
			}
			return writeInput(root, n, in, body)
		}()
		if err == nil || errors.Is(err, errInputChanged) || ctx.Err() != nil {
			return err
		}
		st := siteagent.StatusOf(err)
		if st >= 400 && st < 500 && st != http.StatusRequestTimeout && st != http.StatusTooManyRequests {
			return fmt.Errorf("input %q: %w", in.Name, err)
		}
		wait := max(bo.next(), siteagent.RetryAfterOf(err))
		s.log.Info("input not received; asking again", "input", in.Name, "attempt", attempt, "error", err, "retry_in", wait)
		if siteagent.Sleep(ctx, wait) != nil {
			return fmt.Errorf("input %q did not arrive in time: %w", in.Name, err)
		}
	}
}

// openUp makes the job's directory usable by the job, whatever user its
// image runs as: every directory 0777, every file readable and writable
// by all, executable by all when it was by its owner. The directory is
// the pod's own; nothing outside the pod sees it.
func openUp(root *os.Root) error {
	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case p == ".", d.Type()&fs.ModeSymlink != 0:
			// The directory itself is the kubelet's, open to all.
			return nil
		case d.IsDir():
			return root.Chmod(p, 0o777)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := fs.FileMode(0o666)
		if info.Mode().Perm()&0o100 != 0 {
			mode = 0o777
		}
		return root.Chmod(p, mode)
	})
}

// stageOut waits for the job to end, lists its outputs to the server,
// and sends each one wanted until ctx is done (the pod is deleted).
func (s *stager) stageOut(ctx context.Context) error {
	end, err := s.waitEnded(ctx)
	if err != nil {
		return err
	}
	if end.State != siteagent.BatchFinished {
		s.log.Info("the job ended without finishing; there are no outputs to send", "state", end.State)
		return nil
	}
	root, err := os.OpenRoot(s.jobDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	skip := make([]string, 0, len(s.man.Inputs)+1)
	for _, in := range s.man.Inputs {
		skip = append(skip, in.Name)
	}
	if s.man.Credential != "" {
		skip = append(skip, s.man.Credential)
	}
	outs, missing, unreadable, err := listOutputs(root, s.man.Outputs, skip)
	if err != nil {
		return fmt.Errorf("listing the job's outputs: %w", err)
	}
	if outs == nil {
		outs = []siteagent.OutputFile{}
	}
	list := siteagent.PodOutputs{Generation: s.man.Generation, Outputs: outs, Missing: missing, Unreadable: unreadable}
	if err := s.retry(ctx, "listing the outputs", func() error { return s.tc.PostOutputs(ctx, s.man.Key, list) }); err != nil {
		return err
	}
	s.log.Info("outputs listed", "outputs", len(outs), "missing", len(missing), "unreadable", len(unreadable))
	return s.serveOutputs(ctx, root, outs)
}

// retry runs call until it succeeds, ctx is done, or the server refuses
// it for good.
func (s *stager) retry(ctx context.Context, what string, call func() error) error {
	bo := backoff{max: 30 * time.Second}
	for {
		err := call()
		if err == nil || ctx.Err() != nil {
			return err
		}
		st := siteagent.StatusOf(err)
		if st >= 400 && st < 500 && st != http.StatusRequestTimeout && st != http.StatusTooManyRequests && st != http.StatusUnauthorized {
			return fmt.Errorf("%s: %w", what, err)
		}
		wait := max(bo.next(), siteagent.RetryAfterOf(err))
		s.log.Info(what+" failed; trying again", "error", err, "retry_in", wait)
		if siteagent.Sleep(ctx, wait) != nil {
			return nil
		}
	}
}

// serveOutputs answers the server's requests for outputs until ctx is
// done.
func (s *stager) serveOutputs(ctx context.Context, root *os.Root, outs []siteagent.OutputFile) error {
	bo := backoff{max: time.Minute}
	for ctx.Err() == nil {
		wanted, err := s.tc.WantedOutputs(ctx, s.man.Key, siteagent.MaxWaitSeconds*time.Second)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			// The job's token stops working once its outputs are all
			// fetched; the agent deletes the pod soon after.
			wait := max(bo.next(), siteagent.RetryAfterOf(err))
			s.log.Info("asking for wanted outputs failed; asking again", "error", err, "retry_in", wait)
			if siteagent.Sleep(ctx, wait) != nil {
				return nil
			}
			continue
		}
		bo.reset()
		for _, w := range wanted {
			s.send(ctx, root, outs, w)
		}
	}
	return nil
}

// send sends one wanted output, if it is one this pod listed.
func (s *stager) send(ctx context.Context, root *os.Root, outs []siteagent.OutputFile, w siteagent.WantedOutput) {
	if w.N < 0 || w.N >= len(outs) || outs[w.N].Name != w.Name || outs[w.N].Size != w.Size || outs[w.N].SHA256 != w.SHA256 {
		s.log.Warn("refusing to send an output this pod did not list", "n", w.N, "name", w.Name)
		return
	}
	f, err := openOutput(root, outs[w.N])
	if err != nil {
		s.log.Warn("cannot send an output", "output", w.Name, "error", err)
		return
	}
	defer func() { _ = f.Close() }()
	if err := s.tc.SendOutput(ctx, s.man.Key, w, f); err != nil {
		s.log.Warn("sending an output failed; the access point asks again", "output", w.Name, "error", err)
		return
	}
	s.log.Info("output sent", "output", w.Name, "bytes", w.Size)
}

// waitEnded waits for the agent's mark of the job's end on the pod, as
// the Downward API shows the pod's annotations.
func (s *stager) waitEnded(ctx context.Context) (podEndedMark, error) {
	tick := time.NewTicker(s.poll)
	defer tick.Stop()
	for {
		if end, ok := readEnded(s.podInfo); ok && end.Generation == s.man.Generation {
			return end, nil
		}
		select {
		case <-ctx.Done():
			return podEndedMark{}, ctx.Err()
		case <-tick.C:
		}
	}
}

// readEnded reads the ended annotation from a Downward API annotations
// file: one key="value" per line, the value quoted as Go quotes it.
func readEnded(path string) (podEndedMark, bool) {
	f, err := os.Open(path) //nolint:gosec // the pod's own Downward API volume
	if err != nil {
		return podEndedMark{}, false
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok || k != kubeAnnotEnded {
			continue
		}
		raw, err := strconv.Unquote(v)
		if err != nil {
			return podEndedMark{}, false
		}
		var end podEndedMark
		if json.Unmarshal([]byte(raw), &end) != nil {
			return podEndedMark{}, false
		}
		return end, true
	}
	return podEndedMark{}, false
}
