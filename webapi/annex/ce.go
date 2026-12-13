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

package annex

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// An annex on an HTCondor-CE: the glidein is a grid job the access
// point's gridmanager sends to the CE's schedd (grid_resource = condor),
// authenticated with a SciToken this server signs for the job's owner.
// The CE routes it to its own batch system.

// CE names in the glidein's sandbox and in a launch.
const (
	// CETokenFile is the SciToken the gridmanager presents to the CE.
	// It stays on the access point: the CE is not sent it.
	CETokenFile = "ce.scitoken"
	// CEQueue is the one queue a CE has: whatever its routes choose.
	CEQueue = "default"
	// DefaultCEPort is HTCondor-CE's port.
	DefaultCEPort = 9619
	// CEMemoryPerCoreMB is the memory a CE glidein asks for per core
	// (the CE's maxMemory); the glidein offers nine tenths of it.
	CEMemoryPerCoreMB = 2048
	// CEDefaultCores is a CE glidein's cores when the launch names none.
	CEDefaultCores = 1
)

// CEScopes are the SciToken scopes a CE's schedd needs from the
// gridmanager: HTCondor reads all of create, modify and cancel as WRITE,
// and read as READ.
var CEScopes = []string{"compute.create", "compute.read", "compute.modify", "compute.cancel"}

// CEConfig is one HTTP_API_ANNEX_CE_<name>_* instance, as configured.
type CEConfig struct {
	Name      string
	Label     string
	Schedd    string
	Collector string
	Audience  string
	// Groups are HTTP_API_ANNEX_CE_<name>_GROUPS, parsed: who may see
	// and launch on the CE ("*" is everyone, none is nobody).
	Groups []string
}

// CE is a configured HTCondor-CE, its defaults filled in.
type CE struct {
	Name  string
	Label string
	// Schedd is the CE's schedd name; Collector its collector, host:port.
	Schedd    string
	Collector string
	// Audience is the aud of the SciToken the CE is sent.
	Audience string
	Groups   []string
}

var (
	ceHostPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
	ceCollectorPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}:[0-9]{1,5}$`)
)

// Limits on a CE's label and audience.
const (
	maxCELabel    = 64
	maxCEAudience = 255
)

// NewCE checks a CE's configuration and fills in its defaults: the
// collector's port is 9619, the schedd is named for the collector's
// host, the audience is the collector (HTCondor-CE's own default,
// $(COLLECTOR_HOST)), and the label is the name.
func NewCE(c CEConfig) (CE, error) {
	ce := CE{Name: c.Name, Groups: c.Groups}
	if !clusterPattern.MatchString(c.Name) {
		return ce, fmt.Errorf("the name %q is not 1 to 32 lower-case letters, digits or '-'", c.Name)
	}
	collector := strings.TrimSpace(c.Collector)
	if collector == "" {
		return ce, fmt.Errorf("no COLLECTOR: name the CE's collector, host or host:port")
	}
	host, port, err := splitCEAddress(collector)
	if err != nil {
		return ce, err
	}
	ce.Collector = net.JoinHostPort(host, strconv.Itoa(port))
	ce.Schedd = strings.TrimSpace(c.Schedd)
	if ce.Schedd == "" {
		ce.Schedd = host
	}
	if !scheddPattern.MatchString(ce.Schedd) {
		return ce, fmt.Errorf("the SCHEDD %q is not a schedd name", ce.Schedd)
	}
	ce.Audience = strings.TrimSpace(c.Audience)
	if ce.Audience == "" {
		ce.Audience = ce.Collector
	}
	if len(ce.Audience) > maxCEAudience || strings.ContainsFunc(ce.Audience, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || r == '"' || r == '\\'
	}) {
		return ce, fmt.Errorf("the AUDIENCE %q is not one word of at most %d characters", ce.Audience, maxCEAudience)
	}
	ce.Label = strings.TrimSpace(c.Label)
	if ce.Label == "" {
		ce.Label = c.Name
	}
	if len([]rune(ce.Label)) > maxCELabel || strings.ContainsFunc(ce.Label, unicode.IsControl) {
		return ce, fmt.Errorf("the LABEL %q is longer than %d characters or has a control character", ce.Label, maxCELabel)
	}
	return ce, nil
}

// splitCEAddress reads host or host:port; the port defaults to 9619.
func splitCEAddress(addr string) (string, int, error) {
	host, portText := addr, ""
	if h, p, err := net.SplitHostPort(addr); err == nil {
		host, portText = h, p
	}
	if !ceHostPattern.MatchString(host) {
		return "", 0, fmt.Errorf("the COLLECTOR %q is not host or host:port", addr)
	}
	if portText == "" {
		return host, DefaultCEPort, nil
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("the COLLECTOR %q has no valid port", addr)
	}
	return host, port, nil
}

// CEQueues is a CE's one queue, for a launch form: its glideins ask for
// cores, and run for hours, up to the annex's own limits.
func CEQueues() []Queue {
	return []Queue{{
		Name: CEQueue, Label: "The CE's default route", Default: true,
		MaxHours: MaxHours, MaxNodes: MaxNodes, Cores: CEDefaultCores, MaxCores: MaxCores,
	}}
}

// ceSubmitFile is a CE glidein's submit file. The gridmanager sends the
// job to the CE's schedd, authenticating with the SciToken spooled
// beside the glidein: ScitokensFile names it in the job's Iwd, which is
// the job's spool directory once its input is spooled. The CE gets the
// glidein and its IDTOKEN but neither the SciToken nor its path, and is
// asked for cores, memory and walltime as HTCondor-CE's job router reads
// them (xcount, maxMemory in MB, maxWallTime in minutes).
func (l *Launch) ceSubmitFile() (string, error) {
	inputs := []string{TokenFile}
	if l.Customize.ExecuteConfig != "" {
		inputs = append(inputs, ConfigFile)
	}
	lines := []string{
		"# An annex glidein on " + l.Title + ", from the HTCondor API server.",
		"universe = grid",
		"grid_resource = condor " + l.CESchedd + " " + l.CECollector,
		`+ScitokensFile = strcat(Iwd, "/` + CETokenFile + `")`,
		"+remote_ScitokensFile = undefined",
		"+remote_TransferInput = " + adString(strings.Join(inputs, ",")),
		"executable = " + ExecutableName,
		`arguments = "` + strings.Join(l.Arguments(), " ") + `"`,
		"transfer_input_files = " + strings.Join(append(inputs, CETokenFile), ", "),
		"transfer_output_files = " + LogFile,
		"output = " + StdoutFile,
		"error = " + StderrFile,
		"log = glidein.log",
		"batch_name = " + l.AnnexName,
		"+xcount = " + strconv.Itoa(l.Cores),
		"+maxWallTime = " + strconv.Itoa(l.Hours*60),
	}
	if l.MemoryMB > 0 {
		lines = append(lines, "+maxMemory = "+strconv.FormatInt(l.MemoryMB, 10))
	}
	return joinSubmit(append(lines, l.closingLines()...))
}
