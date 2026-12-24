package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

type ControllerIPAMMetrics struct {
	ipamAllocated     prometheus.Gauge
	ipamAllocations   *prometheus.CounterVec
	reconcileTotal    *prometheus.CounterVec
	reconcileDuration prometheus.Histogram
}

func NewControllerIPAMMetrics(reg prometheus.Registerer) *ControllerIPAMMetrics {
	factory := promauto.With(reg)

	return &ControllerIPAMMetrics{
		ipamAllocated: factory.NewGauge(prometheus.GaugeOpts{
			Name: "microlb_ipam_allocated",
			Help: "Number of VIPs currently allocated by the IPAM.",
		}),
		ipamAllocations: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "microlb_ipam_allocations_total",
			Help: "Total number of IPAM allocation attempts by result.",
		}, []string{"result"}),
		reconcileTotal: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "microlb_controller_reconcile_total",
			Help: "Total number of controller reconcile attempts by result.",
		}, []string{"result"}),
		reconcileDuration: factory.NewHistogram(prometheus.HistogramOpts{
			Name:    "microlb_controller_reconcile_duration_seconds",
			Help:    "Controller reconcile duration in seconds.",
			Buckets: prometheus.DefBuckets,
		}),
	}
}

func (m *ControllerIPAMMetrics) SetAllocated(n int) {
	m.ipamAllocated.Set(float64(n))
}

func (m *ControllerIPAMMetrics) IncAllocationSuccess() {
	m.ipamAllocations.WithLabelValues("success").Inc()
}

func (m *ControllerIPAMMetrics) IncAllocationError() {
	m.ipamAllocations.WithLabelValues("error").Inc()
}

func (m *ControllerIPAMMetrics) ObserveReconcile(d time.Duration, err error) {
	result := "success"
	if err != nil {
		result = "error"
	}
	m.reconcileTotal.WithLabelValues(result).Inc()
	m.reconcileDuration.Observe(d.Seconds())
}
