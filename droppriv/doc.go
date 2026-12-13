// Package droppriv manages the privileges of a daemon that starts as root and runs as the
// HTCondor service account, following HTCondor's set_priv model.
//
// # Dropping and regaining privileges
//
// Manager.Start changes the process's effective uid and gid to the condor account, which
// comes from CONDOR_IDS, else CONDOR_USER, else the "condor" user. The real and saved uid
// stay root, so a single OS thread can briefly regain root for one operation: the *AsRoot
// functions (OpenAsRoot, ReadFileAsRoot, ListenAsRoot, ...) do that, and the per-user
// functions (Open, OpenFile, MkdirAll, Chown) switch the thread to a named user instead.
// RunAsCondor runs a function as the condor account.
//
// # Starting child processes
//
// Because the real and saved uid of a dropped daemon are root, a child started with a
// plain exec.Cmd.Start inherits them: it begins with effective uid condor and real uid
// root. Start helper programs through this package instead:
//
//   - StartAsCondor starts the child as the condor account. Its real, effective and saved
//     uid and gid are all condor's, it has no supplementary groups and no capabilities.
//   - StartAsUser does the same for another named, non-root account.
//
// Both only set cmd.SysProcAttr.Credential; the caller configures the rest of the
// exec.Cmd and calls Wait. When the process is not privileged to change users (a
// development run as an ordinary user), both start the child as the current user.
// Setting a child's user is implemented on Linux only; elsewhere the child runs as the
// current user.
//
// Manager.Start also installs StartAsCondor as the config package's CommandStarter
// (config.SetCommandStarter), so a configuration command the daemon reads after the
// drop (`include command : ...`) starts as the condor account. Manager.Stop removes it.
package droppriv
