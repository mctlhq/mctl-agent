// Copyright 2025 MCTL Authors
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

package metrics

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// TestOpenTicketsExposition pins the exported name, type, help and labels,
// which dashboards and the MctlAgentMetricsAbsent rule depend on, and that
// Replace drops series missing from the new snapshot.
func TestOpenTicketsExposition(t *testing.T) {
	OpenTickets.Replace(map[OpenTicketsKey]float64{
		{Status: "open", Source: "alertmanager"}: 2,
		{Status: "analyzing", Source: "polling"}: 1,
	})
	OpenTickets.Replace(map[OpenTicketsKey]float64{
		{Status: "open", Source: "alertmanager"}: 3,
	})
	want := `
# HELP mctl_agent_open_tickets Non-terminal tickets by status and source.
# TYPE mctl_agent_open_tickets gauge
mctl_agent_open_tickets{source="alertmanager",status="open"} 3
`
	if err := testutil.GatherAndCompare(prometheus.DefaultGatherer, strings.NewReader(want), "mctl_agent_open_tickets"); err != nil {
		t.Error(err)
	}
}
