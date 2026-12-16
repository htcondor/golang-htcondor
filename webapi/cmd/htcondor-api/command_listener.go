package main

import (
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/golang-htcondor/daemon"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
)

// commandListener is the HTCondor command socket HTTP_API_COMMAND_LISTEN_ADDR
// names: a TCP port of its own carrying CEDAR, beside the HTTP listener.
type commandListener struct {
	ln    net.Listener
	serve func(context.Context, net.Listener) error
}

// newCommandListener builds the command server and binds addr for it. The
// server answers the DaemonCore default commands (condor_ping,
// condor_reconfig, condor_off) and, when the daemon keeps an audit journal,
// AUDIT_READ of it (see audit.ReadServer.Register). Each command is authorized
// by the daemon's ALLOW_/DENY_ policy for subsystem HTTP_API and negotiated
// under the SEC_ policy of its level. It returns nil when addr is empty. Call
// it after d.Listener.
func newCommandListener(ctx context.Context, d *daemon.Daemon, addr string) (*commandListener, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, nil
	}
	sec, err := d.ServerSecurityConfig(commands.DC_NOP, "DAEMON")
	if err != nil {
		return nil, fmt.Errorf("security config: %w", err)
	}
	srv := cedarserver.New(sec)
	if err := d.InstallSecurityLevels(srv); err != nil {
		return nil, fmt.Errorf("per-level security config: %w", err)
	}
	az, err := d.NewAuthz(daemon.AuthzOptions{})
	if err != nil {
		return nil, fmt.Errorf("authorization policy: %w", err)
	}
	srv.Authorizer = az.Authorize
	d.RegisterDefaultCommands(srv)
	// Serve installs the audit hook and registers AUDIT_READ, so it runs
	// here, before anything serves srv.
	serve := az.Serve(srv, d.Slog())

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("binding %s %s: %w", knobs.CommandListenAddr.Name(), addr, err)
	}
	return &commandListener{ln: ln, serve: serve}, nil
}

// serveDaemon runs the daemon lifecycle with serveHTTP on ln and, when cmd is
// not nil, the command server on cmd's socket.
func serveDaemon(ctx context.Context, d *daemon.Daemon, ln net.Listener, cmd *commandListener,
	serveHTTP func(context.Context, net.Listener) error) error {
	if cmd == nil {
		return d.Serve(ctx, ln, serveHTTP)
	}
	return d.ServeListeners(ctx, func(ctx context.Context, l net.Listener) error {
		if l == cmd.ln {
			return cmd.serve(ctx, l)
		}
		return serveHTTP(ctx, l)
	}, ln, cmd.ln)
}

// augment returns base followed by setting MyAddress to the command socket,
// the address a CEDAR peer of this daemon dials. A nil cmd returns base.
func (cmd *commandListener) augment(d *daemon.Daemon, base func(*classad.ClassAd)) func(*classad.ClassAd) {
	if cmd == nil {
		return base
	}
	return func(ad *classad.ClassAd) {
		if base != nil {
			base(ad)
		}
		if addr := d.ListenerAddress(cmd.ln); addr != "" {
			ad.InsertAttrString("MyAddress", "<"+addr+">")
		}
	}
}
