package usercli

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/internal/testnet"
)

func TestRenewNeverPrompts(t *testing.T) {
	useTokenHome(t)
	keys := useFakeKeys(t)
	ap := newFakeAP(t)

	path, err := getTokenStorePath()
	if err != nil {
		t.Fatal(err)
	}
	keys.prompt.answers = []string{"pw", "pw"}
	s, err := openTokenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.requested = protectionPassphrase
	if err := s.prepare(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{ap.domain(), "second.example.edu"} {
		s.put(&TokenInfo{TrustDomain: d, ClientID: "c", RefreshToken: "rt", ExpiresAt: time.Now().Add(-time.Hour), IssuerURL: ap.srv.URL})
	}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	asked := keys.prompt.asked

	// The key is cached: renewal opens the store without asking.
	info, err := renewAccessToken(ap.domain(), false)
	if err != nil {
		t.Fatalf("renewal with the key cached: %v", err)
	}
	if info.AccessToken != "at-1" {
		t.Errorf("renewed access token %q, want at-1", info.AccessToken)
	}

	// Not cached: renewal fails rather than ask, even with an answer ready.
	keys.cache.keys = map[string][]byte{}
	keys.prompt.answers = []string{"pw"}
	if _, err := renewAccessToken("second.example.edu", false); !errors.Is(err, errNoPrompt) {
		t.Fatalf("renewal with no cached key = %v, want errNoPrompt", err)
	}
	if keys.prompt.asked != asked {
		t.Errorf("renewal asked for a passphrase %d times", keys.prompt.asked-asked)
	}
}

// captureOutput runs f with stdout and stderr captured.
func captureOutput(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	done := make(chan string)
	go func() {
		data, _ := io.ReadAll(r)
		done <- string(data)
	}()
	f()
	_ = w.Close()
	return <-done
}

func TestTokenRefreshQuietSaysNothing(t *testing.T) {
	useTokenHome(t)
	t.Setenv(unattendedEnv, "")
	savedTimeout := httpTimeout
	t.Cleanup(func() { httpTimeout = savedTimeout })

	// A store whose renewal fails: nothing listens at the issuer.
	path, err := getTokenStorePath()
	if err != nil {
		t.Fatal(err)
	}
	s, err := openTokenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.requested = protectionNone
	if err := s.prepare(); err != nil {
		t.Fatal(err)
	}
	s.put(&TokenInfo{TrustDomain: "down.example", ClientID: "c", RefreshToken: "rt",
		ExpiresAt: time.Now().Add(-time.Hour), IssuerURL: testnet.HangUpURL(t)})
	if err := s.save(); err != nil {
		t.Fatal(err)
	}

	var runErr error
	out := captureOutput(t, func() { runErr = runTokenRefresh([]string{"--quiet"}) })
	if runErr != nil {
		t.Errorf("--quiet returned %v; HTCondor would read nothing into it, but it must not fail", runErr)
	}
	if out != "" {
		t.Errorf("--quiet wrote %q; HTCondor reads an include command's output as configuration", out)
	}
	if f, ok := loadRefreshFailures()["down.example"]; !ok || f.Error == "" {
		t.Error("the failure was not recorded for the backoff")
	}

	// Run by hand, the same failure is reported.
	t.Setenv(unattendedEnv, "")
	out = captureOutput(t, func() { runErr = runTokenRefresh(nil) })
	if runErr == nil || !strings.Contains(out, "down.example") {
		t.Errorf("attended refresh: err=%v output=%q", runErr, out)
	}
}

func TestTokenRefreshDoesNothingInsideItself(t *testing.T) {
	useTokenHome(t)
	t.Setenv(unattendedEnv, "1")
	out := captureOutput(t, func() {
		if err := runTokenRefresh(nil); err != nil {
			t.Errorf("nested refresh: %v", err)
		}
	})
	if out != "" {
		t.Errorf("nested refresh wrote %q", out)
	}
}

func TestTokenAutorefresh(t *testing.T) {
	useTokenHome(t)
	home := useSSHHome(t, "")
	userConfig := filepath.Join(home, ".condor", "user_config")
	writeFile(t, userConfig, "MY_SETTING = 1\n", 0o644)

	captureOutput(t, func() {
		if err := runTokenAutorefresh([]string{"enable"}); err != nil {
			t.Errorf("enable: %v", err)
		}
	})
	program, err := thisProgram()
	if err != nil {
		t.Fatal(err)
	}
	line, err := autorefreshLine(program)
	if err != nil {
		t.Fatal(err)
	}
	got := readFile(t, userConfig)
	if !strings.HasPrefix(got, "MY_SETTING = 1\n") || !strings.Contains(got, line+"\n") {
		t.Fatalf("user_config after enable:\n%s", got)
	}
	out := captureOutput(t, func() {
		if err := runTokenAutorefresh([]string{"status"}); err != nil {
			t.Errorf("status: %v", err)
		}
	})
	if !strings.HasPrefix(out, "Enabled") {
		t.Errorf("status = %q", out)
	}
	captureOutput(t, func() {
		if err := runTokenAutorefresh([]string{"disable"}); err != nil {
			t.Errorf("disable: %v", err)
		}
	})
	if got := readFile(t, userConfig); strings.Contains(got, "include command") || !strings.HasPrefix(got, "MY_SETTING = 1\n") {
		t.Errorf("user_config after disable:\n%s", got)
	}
}
