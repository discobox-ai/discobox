// Package metrictest reads the metrics a test's code records, in memory.
package metrictest

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// Reader collects what was recorded since Install.
type Reader struct {
	reader *metric.ManualReader
}

// Install makes a global meter provider that keeps metrics in memory, for the
// length of the test. Instruments are made when what records them is built,
// so it comes before that. The provider is the process's: a test that installs
// one does not run in parallel.
func Install(t *testing.T) *Reader {
	t.Helper()
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(previous)
		_ = provider.Shutdown(context.Background())
	})
	return &Reader{reader: reader}
}

// Collect reads the named metric now, keyed by each series' attributes as
// `key=value,key=value` in key order: a counter's or a gauge's value, or how
// many values a histogram holds. A metric with no series is an empty map.
func (r *Reader) Collect(t *testing.T, name string) map[string]float64 {
	t.Helper()
	values := map[string]float64{}
	switch data := r.data(t, name).(type) {
	case nil:
	case metricdata.Sum[int64]:
		for _, point := range data.DataPoints {
			values[key(point.Attributes)] = float64(point.Value)
		}
	case metricdata.Gauge[int64]:
		for _, point := range data.DataPoints {
			values[key(point.Attributes)] = float64(point.Value)
		}
	case metricdata.Gauge[float64]:
		for _, point := range data.DataPoints {
			values[key(point.Attributes)] = point.Value
		}
	case metricdata.Histogram[float64]:
		for _, point := range data.DataPoints {
			values[key(point.Attributes)] = float64(point.Count)
		}
	default:
		t.Fatalf("metric %s is a %T", name, data)
	}
	return values
}

// HistogramSum is the sum of the values in the named histogram's series.
func (r *Reader) HistogramSum(t *testing.T, name, series string) float64 {
	t.Helper()
	data, _ := r.data(t, name).(metricdata.Histogram[float64])
	for _, point := range data.DataPoints {
		if key(point.Attributes) == series {
			return point.Sum
		}
	}
	t.Fatalf("histogram %s has no series %q", name, series)
	return 0
}

func (r *Reader) data(t *testing.T, name string) metricdata.Aggregation {
	t.Helper()
	var collected metricdata.ResourceMetrics
	if err := r.reader.Collect(context.Background(), &collected); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == name {
				return m.Data
			}
		}
	}
	return nil
}

func key(set attribute.Set) string {
	return set.Encoded(attribute.DefaultEncoder())
}
