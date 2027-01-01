package metrics

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wfv1 "github.com/argoproj/argo-workflows/v4/pkg/apis/workflow/v1alpha1"
)

func TestValidateMetricValuesRequiresExactlyOneType(t *testing.T) {
	gauge := &wfv1.Gauge{Value: "1"}
	counter := &wfv1.Counter{Value: "1"}
	histogram := &wfv1.Histogram{Value: "1", Buckets: []wfv1.Amount{{Value: json.Number("0.5")}, {Value: json.Number("1")}}}

	t.Run("no type", func(t *testing.T) {
		assert.EqualError(t, ValidateMetricValues(&wfv1.Prometheus{}), "exactly one of gauge, counter or histogram must be specified")
	})
	t.Run("multiple types", func(t *testing.T) {
		assert.EqualError(t, ValidateMetricValues(&wfv1.Prometheus{Gauge: gauge, Counter: counter}), "exactly one of gauge, counter or histogram must be specified")
		assert.EqualError(t, ValidateMetricValues(&wfv1.Prometheus{Gauge: gauge, Counter: counter, Histogram: histogram}), "exactly one of gauge, counter or histogram must be specified")
	})
	t.Run("exactly one type", func(t *testing.T) {
		require.NoError(t, ValidateMetricValues(&wfv1.Prometheus{Gauge: gauge}))
		require.NoError(t, ValidateMetricValues(&wfv1.Prometheus{Counter: counter}))
		require.NoError(t, ValidateMetricValues(&wfv1.Prometheus{Histogram: histogram}))
	})
}

func TestMetricNames(t *testing.T) {
	valid := []string{
		"metric",
		"metric_name",
	}
	for _, name := range valid {
		assert.True(t, IsValidMetricName(name), name)
	}
	invalid := []string{
		"metric.this",
		"metric:this",
		"metric[this]",
	}

	for _, name := range invalid {
		assert.False(t, IsValidMetricName(name), name)
	}
}
