package usercli

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/htcondor/golang-htcondor/config"
)

// "token autorefresh" puts "token refresh --quiet" into the user's HTCondor
// configuration as an include command, so every HTCondor tool -- condor_q,
// condor_submit, the Python bindings -- renews the tokens it is about to
// use. HTCondor reads an included command's output as configuration and
// ignores its exit status, which is why the refresh it runs prints nothing
// and always succeeds.

const autorefreshBlock = "token autorefresh"

func printTokenAutorefreshHelp() {
	fmt.Print(`USAGE:
    htcondor-api token autorefresh enable|disable|status

DESCRIPTION:
    Renew your tokens before every HTCondor tool runs. 'enable' adds a line to
    your HTCondor user configuration (USER_CONFIG_FILE, ~/.condor/user_config
    unless your site changed it):

        include command : <this program> token refresh --quiet

    so condor_q, condor_submit and the rest run 'token refresh' first. It
    renews only through stored refresh tokens, prints nothing, and costs a
    file read when nothing needs renewing. 'disable' removes the line.

    HTCondor does not read a user configuration for root, so this has no
    effect there.

SEE ALSO:
    htcondor-api token refresh   What the line runs
`)
}

func runTokenAutorefresh(args []string) error {
	fs := flag.NewFlagSet("token autorefresh", flag.ContinueOnError)
	help := fs.Bool("help", false, "")
	fs.BoolVar(help, "h", false, "")
	positional, err := parseCommandFlags(fs, args)
	if err != nil {
		return err
	}
	if *help {
		printTokenAutorefreshHelp()
		return nil
	}
	if len(positional) != 1 {
		return errors.New("usage: htcondor-api token autorefresh enable|disable|status")
	}
	path, err := userConfigPath()
	if err != nil {
		return err
	}
	switch positional[0] {
	case "enable":
		program, err := thisProgram()
		if err != nil {
			return err
		}
		line, err := autorefreshLine(program)
		if err != nil {
			return err
		}
		changed, err := setManagedBlock(path, autorefreshBlock, []string{line}, false, 0o644)
		if err != nil {
			return err
		}
		if changed {
			fmt.Printf("HTCondor tools now renew your tokens before they run (%s).\n", path)
		} else {
			fmt.Printf("Already enabled in %s.\n", path)
		}
		return nil
	case "disable":
		changed, err := setManagedBlock(path, autorefreshBlock, nil, false, 0o644)
		if err != nil {
			return err
		}
		if changed {
			fmt.Printf("Removed from %s.\n", path)
		} else {
			fmt.Printf("Not enabled in %s.\n", path)
		}
		return nil
	case "status":
		lines, _, err := readLines(path)
		if err != nil {
			return err
		}
		begin, _, err := findManagedBlock(lines, autorefreshBlock)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if begin >= 0 {
			fmt.Printf("Enabled in %s.\n", path)
		} else {
			fmt.Printf("Not enabled in %s.\n", path)
		}
		return nil
	}
	return fmt.Errorf("unknown autorefresh action %q (want enable, disable or status)", positional[0])
}

// autorefreshLine is the include command line for program. HTCondor splits
// the command into arguments by its own rules: on whitespace, or, when the
// whole command is in double quotes, as V2 arguments with single quotes
// grouping.
func autorefreshLine(program string) (string, error) {
	if strings.ContainsAny(program, "\"$\n\r") {
		return "", fmt.Errorf("cannot put %q in an HTCondor configuration line", program)
	}
	command := program + " token refresh --quiet"
	if strings.ContainsAny(program, " \t'") {
		command = "\"'" + strings.ReplaceAll(program, "'", "''") + "' token refresh --quiet\""
	}
	return "include command : " + command, nil
}

// userConfigPath is where HTCondor reads the user configuration from:
// USER_CONFIG_FILE, taken as is when absolute and in ~/.condor otherwise.
func userConfigPath() (string, error) {
	name := "user_config"
	if cfg, err := config.New(); err == nil {
		if v, ok := cfg.Get("USER_CONFIG_FILE"); ok {
			name = v
		}
	}
	if name == "" {
		return "", errors.New("USER_CONFIG_FILE is empty, so HTCondor reads no user configuration here")
	}
	if filepath.IsAbs(name) {
		return name, nil
	}
	home, err := passwdHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".condor", name), nil
}

// passwdHome is the home directory as HTCondor and OpenSSH find it, from
// the password database, which is not always $HOME. Go falls back to
// $HOME when it cannot read the database. A variable for tests.
var passwdHome = lookupPasswdHome

func lookupPasswdHome() (string, error) {
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		return u.HomeDir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding your home directory: %w", err)
	}
	return home, nil
}

// thisProgram is the absolute path of the running binary, for a
// configuration line that runs it again later.
func thisProgram() (string, error) {
	program, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("finding this program: %w", err)
	}
	return program, nil
}
