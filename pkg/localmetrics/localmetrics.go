package localmetrics

import (
	"github.com/prometheus/client_golang/prometheus"
)

var (
	// MetricMustGatherTotal counts successfully created MustGather Jobs.
	MetricMustGatherTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "must_gather_operator_must_gather_total",
		Help: "Number of MustGather Jobs created successfully",
	})

	// MetricMustGatherErrors counts persisted terminal MustGather failures.
	MetricMustGatherErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "must_gather_operator_must_gather_errors",
		Help: "Number of MustGathers with a persisted terminal failure",
	})

	// MetricMustGatherValidationErrors counts the pre-Job subset of terminal failures.
	MetricMustGatherValidationErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "must_gather_operator_must_gather_validation_errors",
		Help: "Number of MustGathers with a persisted terminal pre-Job validation failure",
	})

	// MetricsList collector list exported to metrics server
	MetricsList = []prometheus.Collector{
		MetricMustGatherTotal,
		MetricMustGatherErrors,
		MetricMustGatherValidationErrors,
	}
)
