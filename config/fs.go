package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// errNotFromFS is the reason a construct that reaches past the files is
// refused when the configuration is read from ConfigOptions.FS.
const errNotFromFS = "this configuration is read from an fs.FS, without access to the local host"

// fsPath turns name, a configuration file path from a directive or a
// knob, into a path in ConfigOptions.FS. The FS root stands where the
// working directory stands for HTCondor, so a relative name is taken
// from the root. "./x" and "a//b" are cleaned; an empty name, an
// absolute one and one with a ".." element are refused.
func fsPath(name string) (string, error) {
	if name == "" {
		return "", errors.New("config: empty configuration file path")
	}
	if strings.HasPrefix(name, "/") || filepath.IsAbs(name) || filepath.VolumeName(name) != "" {
		return "", fmt.Errorf("config: %q is an absolute path; configuration read from an fs.FS names files relative to its root", name)
	}
	for _, elem := range strings.Split(name, "/") {
		if elem == ".." {
			return "", fmt.Errorf("config: %q has a \"..\" element; configuration read from an fs.FS cannot leave its root", name)
		}
	}
	p := path.Clean(name)
	if !fs.ValidPath(p) {
		return "", fmt.Errorf("config: %q is not a valid fs.FS path", name)
	}
	return p, nil
}

// sourceName is the name a configuration file is guarded against
// circular includes by and reported under in Files and Origin: its
// path in the FS when there is one, else the path made absolute.
func (c *Config) sourceName(name string) (string, error) {
	if c.options.FS == nil {
		return absOrSelf(name), nil
	}
	return fsPath(name)
}

// openSource opens a configuration file. With an FS it opens key, the
// FS path sourceName returned; without, name as written, which is what
// HTCondor opens.
func (c *Config) openSource(name, key string) (fs.File, error) {
	if c.options.FS != nil {
		return c.options.FS.Open(key)
	}
	//nolint:gosec // G304: configuration paths come from the configuration itself
	return os.Open(name)
}

// statSource is os.Stat, or fs.Stat in the FS.
func (c *Config) statSource(name string) (fs.FileInfo, error) {
	if c.options.FS != nil {
		return fs.Stat(c.options.FS, name)
	}
	return os.Stat(name)
}

// readSourceDir is os.ReadDir, or fs.ReadDir in the FS. Both sort the
// entries by name.
func (c *Config) readSourceDir(dir string) ([]fs.DirEntry, error) {
	if c.options.FS != nil {
		return fs.ReadDir(c.options.FS, dir)
	}
	return os.ReadDir(dir)
}

// joinSource joins a directory and a file name the way the source's
// paths are spelled: slash-separated in an FS, the OS's way on disk.
func (c *Config) joinSource(dir, name string) string {
	if c.options.FS != nil {
		return path.Join(dir, name)
	}
	return filepath.Join(dir, name)
}

// globSource is filepath.Glob, or fs.Glob in the FS with the pattern
// checked by fsPath first. Both return matches in name order within
// each directory.
func (c *Config) globSource(pattern string) ([]string, error) {
	if c.options.FS == nil {
		return filepath.Glob(pattern)
	}
	p, err := fsPath(pattern)
	if err != nil {
		return nil, err
	}
	return fs.Glob(c.options.FS, p)
}

// commandRefused is the error for reading a command's output as
// configuration when the configuration is read from an FS, or nil.
func (c *Config) commandRefused(command string) error {
	if c.options.FS == nil {
		return nil
	}
	return fmt.Errorf("config: cannot run %q: %s", command, errNotFromFS)
}
