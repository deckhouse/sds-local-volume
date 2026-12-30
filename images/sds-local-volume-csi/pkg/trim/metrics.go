/*
Copyright 2026 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package trim

import (
	"fmt"

	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"
	"github.com/deckhouse/deckhouse/pkg/metrics-storage/options"
)

const (
	runsMetric    = "sds_local_volume_csi_trim_runs_total"
	hungMetric    = "sds_local_volume_csi_trim_hung"
	failingMetric = "sds_local_volume_csi_trim_failing_volumes"

	resultLabel = "result"
)

// metrics have no volume label: the number of series does not depend on the
// number of volumes, and the log of the driver names the volume.
type metrics struct {
	st metricsstorage.Storage
}

func newMetrics(st metricsstorage.Storage) (*metrics, error) {
	if _, err := st.RegisterCounter(runsMetric, []string{resultLabel},
		options.WithHelp("Finished trims of the filesystems on thin volumes, partitioned by result: success, unsupported, error.")); err != nil {
		return nil, fmt.Errorf("register %s: %w", runsMetric, err)
	}
	if _, err := st.RegisterGauge(hungMetric, nil,
		options.WithHelp("1 while a single trim call has been in the kernel for longer than 10 minutes, 0 otherwise.")); err != nil {
		return nil, fmt.Errorf("register %s: %w", hungMetric, err)
	}
	if _, err := st.RegisterGauge(failingMetric, nil,
		options.WithHelp("Volumes mounted on the node whose last trim ended with an error.")); err != nil {
		return nil, fmt.Errorf("register %s: %w", failingMetric, err)
	}
	m := &metrics{st: st}
	for _, r := range []result{resultSuccess, resultUnsupported, resultError} {
		st.CounterAdd(runsMetric, 0, map[string]string{resultLabel: string(r)})
	}
	m.hung(false)
	m.failing(0)
	return m, nil
}

func (m *metrics) finished(r result) {
	m.st.CounterAdd(runsMetric, 1, map[string]string{resultLabel: string(r)})
}

func (m *metrics) hung(hung bool) {
	value := 0.0
	if hung {
		value = 1
	}
	m.st.GaugeSet(hungMetric, value, nil)
}

func (m *metrics) failing(volumes int) {
	m.st.GaugeSet(failingMetric, float64(volumes), nil)
}
