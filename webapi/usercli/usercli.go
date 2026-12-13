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

// Package usercli is the part of htcondor-api a person runs on their own
// machine: "token", which signs in to an access point and keeps its
// tokens, and "ssh", which sets up its SSH gateway. The server binary and
// the client build (cmd/htcondor-api-client) both dispatch to it.
package usercli

import (
	"fmt"
	"os"
)

// IsCommand reports whether name is a command this package runs.
func IsCommand(name string) bool {
	switch name {
	case "token", "ssh":
		return true
	}
	return false
}

// Run runs a command IsCommand accepts and returns the process's exit
// status.
func Run(command string, args []string) int {
	var err error
	switch command {
	case "token":
		err = runTokenCommand(args)
	case "ssh":
		err = runSSHCommand(args)
	default:
		err = fmt.Errorf("unknown command %q", command)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "htcondor-api %s: %v\n", command, err)
		return 1
	}
	return 0
}
