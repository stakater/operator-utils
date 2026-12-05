package publisher

import (
	"context"
	"runtime"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// collectBytes is the heap allocated per series by one collection of an
// observable gauge with the given number of series.
func collectBytes(t *testing.T, series int, opts ...sdkmetric.Option) uint64 {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(append(opts, sdkmetric.WithReader(reader))...)
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	m := mp.Meter("test")
	g, err := m.Float64ObservableGauge("g")
	if err != nil {
		t.Fatalf("gauge: %v", err)
	}
	attrs := make([]attribute.Set, series)
	for i := range attrs {
		attrs[i] = attribute.NewSet(attribute.Int("i", i))
	}
	if _, err := m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		for _, a := range attrs {
			o.ObserveFloat64(g, 1, metric.WithAttributeSet(a))
		}
		return nil
	}, g); err != nil {
		t.Fatalf("callback: %v", err)
	}
	var rm metricdata.ResourceMetrics
	const rounds = 5
	_ = reader.Collect(context.Background(), &rm) // warm up
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range rounds {
		_ = reader.Collect(context.Background(), &rm)
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / rounds / uint64(series)
}

// Observable aggregations reset every collection, so the SDK allocates each
// series a fresh exemplar reservoir sized by NumCPU on every scrape - pure
// garbage, since callbacks carry no span. The publisher caps it at one.
func TestObservableExemplarReservoirIsNotSizedByCPU(t *testing.T) {
	if runtime.NumCPU() < 4 {
		t.Skipf("NumCPU=%d: the default reservoir is too small to tell apart", runtime.NumCPU())
	}
	const series = 2000
	def := collectBytes(t, series)
	capped := collectBytes(t, series, observableExemplarViews())
	t.Logf("NumCPU=%d bytes/series/collect: default %d, capped %d", runtime.NumCPU(), def, capped)
	if capped*4 > def*3 {
		t.Fatalf("capped reservoir allocates %d B/series, default %d: want at least 25%% less", capped, def)
	}
}
