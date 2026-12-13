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

// Command htcondor-api-client is the part of htcondor-api a person runs on
// their own machine -- "token" and "ssh" -- without the server. An access
// point serves it to /install.sh, which installs it as htcondor-api, so
// it answers to the same commands as the server's binary.
package main

import (
	"fmt"
	"os"

	"github.com/htcondor/golang-htcondor/version"
	"github.com/htcondor/golang-htcondor/webapi/usercli"
)

func usage() {
	fmt.Fprint(os.Stderr, `USAGE:
    htcondor-api <command> [OPTIONS]

COMMANDS:
    token    Sign in to an access point, and keep its tokens
    ssh      Set up an access point's SSH gateway

Run 'htcondor-api <command> --help' for its commands.
`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "-version", "--version", "version":
		fmt.Println("htcondor-api (client)", version.Version)
		return
	case "-h", "-help", "--help", "help":
		usage()
		return
	}
	if !usercli.IsCommand(os.Args[1]) {
		fmt.Fprintf(os.Stderr, "htcondor-api: unknown command %q; this is the client, which runs token and ssh\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	os.Exit(usercli.Run(os.Args[1], os.Args[2:]))
}
