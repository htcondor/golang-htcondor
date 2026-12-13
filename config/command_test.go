package config

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

// These tests change package-level state (the installed CommandStarter and
// droppedFromRoot), so none of them runs in parallel.

func useStarter(t *testing.T, start CommandStarter) {
	t.Helper()
	SetCommandStarter(start)
	t.Cleanup(func() { SetCommandStarter(nil) })
}

func useDroppedFromRoot(t *testing.T, dropped bool) {
	t.Helper()
	orig := droppedFromRoot
	droppedFromRoot = func() bool { return dropped }
	t.Cleanup(func() { droppedFromRoot = orig })
}

// Every spelling of a configuration command goes through the installed starter.
func TestCommandStarterStartsEveryIncludeCommand(t *testing.T) {
	const echo = "echo CMD_VAR = from_command"
	for name, text := range map[string]string{
		"include command":         "include command : " + echo + "\n",
		"include ifexist command": "include ifexist command : " + echo + "\n",
		"include pipe":            "include : " + echo + " |\n",
	} {
		t.Run(name, func(t *testing.T) {
			var started []string
			useStarter(t, func(cmd *exec.Cmd) error {
				started = append(started, strings.Join(cmd.Args, " "))
				return cmd.Start()
			})
			cfg, err := NewFromReader(strings.NewReader(text))
			if err != nil {
				t.Fatalf("NewFromReader: %v", err)
			}
			if len(started) != 1 || started[0] != "sh -c "+echo {
				t.Errorf("starter saw %q, want one `sh -c %s`", started, echo)
			}
			if got, _ := cfg.Get("CMD_VAR"); got != "from_command" {
				t.Errorf("CMD_VAR = %q, want from_command", got)
			}
		})
	}

	// LOCAL_CONFIG_FILE splits its list on spaces, so its command is one word.
	t.Run("LOCAL_CONFIG_FILE pipe", func(t *testing.T) {
		var started []string
		useStarter(t, func(cmd *exec.Cmd) error {
			started = append(started, strings.Join(cmd.Args, " "))
			return cmd.Start()
		})
		cfg := NewEmpty()
		cfg.Set("LOCAL_CONFIG_FILE", "true|")
		if err := cfg.processLocalConfigFile(); err != nil {
			t.Fatalf("processLocalConfigFile: %v", err)
		}
		if len(started) != 1 || started[0] != "sh -c true" {
			t.Errorf("starter saw %q, want one `sh -c true`", started)
		}
	})
}

// A starter's error fails the include, and the command does not run.
func TestCommandStarterErrorFailsInclude(t *testing.T) {
	refused := errors.New("refused")
	useStarter(t, func(*exec.Cmd) error { return refused })

	_, err := NewFromReader(strings.NewReader("include command : echo CMD_VAR = from_command\n"))
	if !errors.Is(err, refused) {
		t.Fatalf("NewFromReader error = %v, want the starter's error", err)
	}

	// The ifexist form tolerates a failed command, so it tolerates this too.
	cfg, err := NewFromReader(strings.NewReader("include ifexist command : echo CMD_VAR = from_command\n"))
	if err != nil {
		t.Fatalf("ifexist: %v", err)
	}
	if got, ok := cfg.Get("CMD_VAR"); ok {
		t.Errorf("CMD_VAR = %q, want unset: the command must not have run", got)
	}
}

// A process that dropped its effective uid from root, with no starter
// installed, refuses to run a configuration command.
func TestCommandRefusedWhenDroppedWithoutStarter(t *testing.T) {
	useDroppedFromRoot(t, true)

	_, err := NewFromReader(strings.NewReader("include command : echo CMD_VAR = from_command\n"))
	if !errors.Is(err, ErrCommandNeedsStarter) {
		t.Fatalf("NewFromReader error = %v, want ErrCommandNeedsStarter", err)
	}

	// With a starter installed, the starter decides.
	called := false
	useStarter(t, func(cmd *exec.Cmd) error {
		called = true
		return cmd.Start()
	})
	cfg, err := NewFromReader(strings.NewReader("include command : echo CMD_VAR = from_command\n"))
	if err != nil {
		t.Fatalf("NewFromReader with starter: %v", err)
	}
	if !called {
		t.Error("starter was not called")
	}
	if got, _ := cfg.Get("CMD_VAR"); got != "from_command" {
		t.Errorf("CMD_VAR = %q, want from_command", got)
	}
}

// SetCommandStarter(nil) goes back to starting the command directly.
func TestSetCommandStarterNilRestoresDefault(t *testing.T) {
	useDroppedFromRoot(t, false)
	SetCommandStarter(func(*exec.Cmd) error { return errors.New("should not be called") })
	SetCommandStarter(nil)

	cfg, err := NewFromReader(strings.NewReader("include command : echo CMD_VAR = from_command\n"))
	if err != nil {
		t.Fatalf("NewFromReader: %v", err)
	}
	if got, _ := cfg.Get("CMD_VAR"); got != "from_command" {
		t.Errorf("CMD_VAR = %q, want from_command", got)
	}
}
