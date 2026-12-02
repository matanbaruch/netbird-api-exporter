package exporters

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
)

type gatherFunc func() ([]*dto.MetricFamily, error)

func (f gatherFunc) Gather() ([]*dto.MetricFamily, error) { return f() }

func TestCacheConcurrentScrapesDoNotFetch(t *testing.T) {
	var calls atomic.Int32
	registry := prometheus.NewRegistry()
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_value", Help: "Test"})
	registry.MustRegister(gauge)
	gauge.Set(42)
	cache := NewCachedGatherer(gatherFunc(func() ([]*dto.MetricFamily, error) { calls.Add(1); return registry.Gather() }))
	cache.Refresh()
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			promhttp.HandlerFor(cache, promhttp.HandlerOpts{}).ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
			if w.Code != 200 {
				t.Errorf("scrape: %d", w.Code)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("scrapes triggered %d API refreshes", calls.Load())
	}
}

func TestCacheKeepsLastSnapshotOnFailure(t *testing.T) {
	fail := false
	registry := prometheus.NewRegistry()
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_value", Help: "Test"})
	registry.MustRegister(g)
	g.Set(42)
	cache := NewCachedGatherer(gatherFunc(func() ([]*dto.MetricFamily, error) {
		if fail {
			return nil, errors.New("API unavailable")
		}
		return registry.Gather()
	}))
	if cache.Ready(time.Minute) {
		t.Fatal("ready before first snapshot")
	}
	cache.Refresh()
	last := cache.lastSuccess
	fail = true
	cache.Refresh()
	metrics, err := cache.Gather()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range metrics {
		if m.GetName() == "test_value" {
			found = true
			if m.Metric[0].GetGauge().GetValue() != 42 {
				t.Fatal("snapshot lost")
			}
		}
	}
	if !found || cache.success || cache.errors != 1 || cache.lastSuccess != last {
		t.Fatal("failure incorrectly published")
	}
	if cache.Ready(time.Nanosecond) {
		t.Fatal("stale snapshot marked ready")
	}
}

func TestSlowRefreshDoesNotBlockScrapesOrOverlap(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	cache := NewCachedGatherer(gatherFunc(func() ([]*dto.MetricFamily, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil, nil
	}))
	done := make(chan struct{})
	go func() { cache.Refresh(); close(done) }()
	<-started
	second := make(chan struct{})
	go func() { cache.Refresh(); close(second) }()
	scraped := make(chan struct{})
	go func() { cache.Gather(); close(scraped) }()
	select {
	case <-scraped:
	case <-time.After(time.Second):
		t.Fatal("scrape blocked on API")
	}
	if calls.Load() != 1 {
		t.Fatal("overlapping API refreshes")
	}
	close(release)
	<-done
	<-second
}

func TestCacheRunCancelsWithoutAnotherRefresh(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	cache := NewCachedGatherer(gatherFunc(func() ([]*dto.MetricFamily, error) { calls.Add(1); cancel(); return nil, nil }))
	cache.Run(ctx, time.Hour)
	if calls.Load() != 1 {
		t.Fatal("unexpected refresh after cancellation")
	}
}
