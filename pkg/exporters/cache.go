package exporters

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/sirupsen/logrus"
)

// CachedGatherer runs one collection at a time. HTTP scrapes only read the last
// complete snapshot; cancelled or concurrent scrapes never start API requests.
type CachedGatherer struct {
	source      prometheus.Gatherer
	refreshMu   sync.Mutex
	mu          sync.RWMutex
	snapshot    []*dto.MetricFamily
	lastSuccess time.Time
	success     bool
	duration    time.Duration
	errors      uint64
	refreshing  bool
}

func NewCachedGatherer(source prometheus.Gatherer) *CachedGatherer {
	return &CachedGatherer{source: source}
}

func (c *CachedGatherer) Refresh() {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	start := time.Now()
	c.mu.Lock()
	c.refreshing = true
	c.mu.Unlock()
	metrics, err := c.source.Gather()
	c.mu.Lock()
	c.duration = time.Since(start)
	c.refreshing = false
	c.success = err == nil
	if err == nil {
		c.snapshot = metrics
		c.lastSuccess = time.Now()
	} else {
		c.errors++
	}
	c.mu.Unlock()
	if err != nil {
		logrus.WithError(err).Error("API metrics refresh failed; retaining last complete snapshot")
	}
}

// Run waits after each refresh, so slow collection cannot build up a queue.
func (c *CachedGatherer) Run(ctx context.Context, interval time.Duration) {
	for {
		if ctx.Err() != nil {
			return
		}
		c.Refresh()
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *CachedGatherer) Ready(maxAge time.Duration) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.lastSuccess.IsZero() && time.Since(c.lastSuccess) <= maxAge
}

func (c *CachedGatherer) Gather() ([]*dto.MetricFamily, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	result := append([]*dto.MetricFamily(nil), c.snapshot...)
	last, age := float64(0), float64(0)
	if !c.lastSuccess.IsZero() {
		last = float64(c.lastSuccess.Unix())
		age = time.Since(c.lastSuccess).Seconds()
	}
	success, refreshing := float64(0), float64(0)
	if c.success {
		success = 1
	}
	if c.refreshing {
		refreshing = 1
	}
	for _, metric := range []struct {
		name, help string
		value      float64
		kind       prometheus.ValueType
	}{
		{"netbird_exporter_refresh_success", "Whether the last API refresh completed without errors", success, prometheus.GaugeValue},
		{"netbird_exporter_refresh_in_progress", "Whether an API refresh is running", refreshing, prometheus.GaugeValue},
		{"netbird_exporter_last_success_timestamp_seconds", "Unix timestamp of the last complete API snapshot; zero before first success", last, prometheus.GaugeValue},
		{"netbird_exporter_snapshot_age_seconds", "Age of the last complete API snapshot; zero before first success", age, prometheus.GaugeValue},
		{"netbird_exporter_refresh_duration_seconds", "Duration of the last API refresh", c.duration.Seconds(), prometheus.GaugeValue},
		{"netbird_exporter_refresh_errors_total", "Number of failed API refreshes", float64(c.errors), prometheus.CounterValue},
	} {
		m := &dto.Metric{}
		if err := prometheus.MustNewConstMetric(prometheus.NewDesc(metric.name, metric.help, nil, nil), metric.kind, metric.value).Write(m); err != nil {
			return nil, err
		}
		typ := dto.MetricType_GAUGE
		if metric.kind == prometheus.CounterValue {
			typ = dto.MetricType_COUNTER
		}
		name, help := metric.name, metric.help
		result = append(result, &dto.MetricFamily{Name: &name, Help: &help, Type: &typ, Metric: []*dto.Metric{m}})
	}
	return result, nil
}

// Fail the whole snapshot on any API error instead of publishing partial/empty data.
var collectionFailure = prometheus.NewDesc("netbird_collection_failure", "API collection failed", nil, nil)
