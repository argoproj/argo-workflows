package metrics

import (
	"context"
	"math"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel/metric"

	"github.com/argoproj/argo-workflows/v4/util/telemetry"
)

// observableGauge holds the latest value of each series of an observable
// gauge, which client-go's work queues and informers set, for the gauge's
// callback to observe.
type observableGauge struct {
	mu     sync.Mutex
	series []*gaugeSeries
}

// gaugeSeries is one series of an observableGauge. Its Set implements
// client-go's gauge metric interfaces.
type gaugeSeries struct {
	name string
	bits atomic.Uint64
}

func (s *gaugeSeries) Set(val float64) {
	s.bits.Store(math.Float64bits(val))
}

func (s *gaugeSeries) value() float64 {
	return math.Float64frombits(s.bits.Load())
}

func (g *observableGauge) add(name string) *gaugeSeries {
	s := &gaugeSeries{name: name}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.series = append(g.series, s)
	return s
}

// register registers g's callback with inst, observing each series by name.
func (g *observableGauge) register(m *Metrics, inst telemetry.BuiltinInstrument, observe func(ctx context.Context, o metric.Observer, val float64, name string)) error {
	return m.GetInstrument(inst.Name()).RegisterCallback(m.Metrics, func(ctx context.Context, o metric.Observer) error {
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, s := range g.series {
			observe(ctx, o, s.value(), s.name)
		}
		return nil
	})
}
