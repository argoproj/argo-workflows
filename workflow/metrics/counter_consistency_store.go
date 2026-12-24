package metrics

import (
	"context"

	"github.com/argoproj/argo-workflows/v4/util/telemetry"
)

// Values of the direction attribute of consistency_store_disagreements_total.
const (
	ConsistencyStoreBehind = "consistency_store_behind"
	LegacyBehind           = "legacy_behind"
)

// addConsistencyStoreMetrics registers the metrics for client-go's
// ConsistencyStore, stopping at the first registration error.
func addConsistencyStoreMetrics(_ context.Context, m *Metrics) error {
	for _, instrument := range []telemetry.BuiltinInstrument{
		telemetry.InstrumentConsistencyStoreDisagreementsTotal,
		telemetry.InstrumentConsistencyStoreNotReadyTotal,
		telemetry.InstrumentConsistencyStoreTimeToReady,
	} {
		if err := m.CreateBuiltinInstrument(instrument); err != nil {
			return err
		}
	}
	return nil
}

// ConsistencyStoreNotReady counts a ConsistencyStore check that found the
// informer for groupResource behind the controller's writes.
func (m *Metrics) ConsistencyStoreNotReady(ctx context.Context, groupResource string) {
	m.AddConsistencyStoreNotReadyTotal(ctx, 1, groupResource)
}

// ConsistencyStoreReady records how long the informer for groupResource took
// to catch up, from the first check that found it behind.
func (m *Metrics) ConsistencyStoreReady(ctx context.Context, seconds float64, groupResource string) {
	m.RecordConsistencyStoreTimeToReady(ctx, seconds, groupResource)
}

// ConsistencyStoreDisagreement counts a disagreement between ConsistencyStore
// and the controller's own check. direction is ConsistencyStoreBehind or
// LegacyBehind.
func (m *Metrics) ConsistencyStoreDisagreement(ctx context.Context, direction string) {
	m.AddConsistencyStoreDisagreementsTotal(ctx, 1, direction)
}
