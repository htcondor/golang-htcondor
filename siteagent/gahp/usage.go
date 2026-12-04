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

package gahp

import (
	"context"
	"fmt"
	"strconv"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
)

// ScheddUsage sets a job's memory use in the local schedd, as the job's
// owner (the GAHP runs as the owner, and authenticates by FS).
type ScheddUsage struct {
	Config *config.Config
	// Address resolves the schedd; nil reads Config.
	Address func() (string, error)
}

// SetUsage sets ResidentSetSize and ImageSize, in KiB.
func (u *ScheddUsage) SetUsage(ctx context.Context, clusterID, procID int, rss, image int64) error {
	resolve := u.Address
	if resolve == nil {
		r, _, err := htcondor.LocalDaemonAddress(u.Config, "SCHEDD")
		if err != nil {
			return fmt.Errorf("finding the local schedd: %w", err)
		}
		resolve = r
	}
	addr, err := resolve()
	if err != nil {
		return fmt.Errorf("finding the local schedd: %w", err)
	}
	attrs := map[string]string{}
	if rss > 0 {
		attrs["ResidentSetSize"] = strconv.FormatInt(rss, 10)
	}
	if image > 0 {
		attrs["ImageSize"] = strconv.FormatInt(image, 10)
	}
	if len(attrs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	s := htcondor.NewSchedd("", addr)
	if u.Config != nil {
		s = s.WithConfig(u.Config)
	}
	return s.EditJob(ctx, clusterID, procID, attrs, nil)
}
