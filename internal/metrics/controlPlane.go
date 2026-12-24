package metrics

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

type ControlPlaneMetrics struct {
	serviceBackends   *prometheus.GaugeVec
	backendUp         *prometheus.GaugeVec
	announcedVIPs     prometheus.Gauge
	bgpSessionUp      *prometheus.GaugeVec
	bgpSessionFlaps   *prometheus.CounterVec
	reconcileTotal    *prometheus.CounterVec
	reconcileDuration prometheus.Histogram
	announceErrors    prometheus.Counter
	withdrawErrors    prometheus.Counter
}

func NewControlPlaneMetrics(reg prometheus.Registerer) *ControlPlaneMetrics {
	factory := promauto.With(reg)

	return &ControlPlaneMetrics{
		serviceBackends: factory.NewGaugeVec(prometheus.GaugeOpts{
			Name: "microlb_service_backends",
			Help: "Number of backends for a service, by state (registered or healthy).",
		}, []string{"service", "protocol", "port", "state"}),
		backendUp: factory.NewGaugeVec(prometheus.GaugeOpts{
			Name: "microlb_backend_up",
			Help: "Whether the health checker considers the backend alive (1) or not (0).",
		}, []string{"backend"}),
		announcedVIPs: factory.NewGauge(prometheus.GaugeOpts{
			Name: "microlb_announced_vips",
			Help: "Number of VIPs currently held by the announcer.",
		}),
		bgpSessionUp: factory.NewGaugeVec(prometheus.GaugeOpts{
			Name: "microlb_bgp_session_up",
			Help: "Whether the BGP session to the peer is established (1) or not (0).",
		}, []string{"peer", "asn"}),
		bgpSessionFlaps: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "microlb_bgp_session_flaps_total",
			Help: "Number of BGP session flaps per peer.",
		}, []string{"peer", "asn"}),
		reconcileTotal: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "microlb_speaker_reconcile_total",
			Help: "Total number of speaker reconcile attempts by result.",
		}, []string{"result"}),
		reconcileDuration: factory.NewHistogram(prometheus.HistogramOpts{
			Name:    "microlb_speaker_reconcile_duration_seconds",
			Help:    "Speaker reconcile duration in seconds.",
			Buckets: prometheus.DefBuckets,
		}),
		announceErrors: factory.NewCounter(prometheus.CounterOpts{
			Name: "microlb_announce_errors_total",
			Help: "Total number of VIP announce errors.",
		}),
		withdrawErrors: factory.NewCounter(prometheus.CounterOpts{
			Name: "microlb_withdraw_errors_total",
			Help: "Total number of VIP withdraw errors.",
		}),
	}
}

func (m *ControlPlaneMetrics) SetServiceBackends(service, protocol string, port uint16, registered, healthy int) {
	portLabel := strconv.Itoa(int(port))
	registeredLabels := prometheus.Labels{
		"service":  service,
		"protocol": protocol,
		"port":     portLabel,
		"state":    "registered",
	}
	healthyLabels := prometheus.Labels{
		"service":  service,
		"protocol": protocol,
		"port":     portLabel,
		"state":    "healthy",
	}

	m.serviceBackends.With(registeredLabels).Set(float64(registered))
	m.serviceBackends.With(healthyLabels).Set(float64(healthy))
}

func (m *ControlPlaneMetrics) DeleteServiceBackends(service, protocol string, port uint16) {
	for _, state := range []string{"registered", "healthy"} {
		m.serviceBackends.DeleteLabelValues(service, protocol, strconv.Itoa(int(port)), state)
	}
}

func (m *ControlPlaneMetrics) SetBackendUp(backend string, up bool) {
	value := 0.0
	if up {
		value = 1
	}
	m.backendUp.WithLabelValues(backend).Set(value)
}

func (m *ControlPlaneMetrics) DeleteBackendUp(backend string) {
	m.backendUp.DeleteLabelValues(backend)
}

func (m *ControlPlaneMetrics) SetAnnouncedVIPs(n int) {
	m.announcedVIPs.Set(float64(n))
}

func (m *ControlPlaneMetrics) SetBGPSessionUp(peer string, asn uint32, up bool) {
	value := 0.0
	if up {
		value = 1
	}
	m.bgpSessionUp.WithLabelValues(peer, strconv.FormatUint(uint64(asn), 10)).Set(value)
}

func (m *ControlPlaneMetrics) DeleteBGPSession(peer string, asn uint32) {
	asnLabel := strconv.FormatUint(uint64(asn), 10)
	m.bgpSessionUp.DeleteLabelValues(peer, asnLabel)
	m.bgpSessionFlaps.DeleteLabelValues(peer, asnLabel)
}

func (m *ControlPlaneMetrics) IncBGPSessionFlap(peer string, asn uint32) {
	m.bgpSessionFlaps.WithLabelValues(peer, strconv.FormatUint(uint64(asn), 10)).Inc()
}

func (m *ControlPlaneMetrics) ObserveReconcile(d time.Duration, err error) {
	result := "success"
	if err != nil {
		result = "error"
	}
	m.reconcileTotal.WithLabelValues(result).Inc()
	m.reconcileDuration.Observe(d.Seconds())
}

func (m *ControlPlaneMetrics) IncAnnounceError() {
	m.announceErrors.Inc()
}

func (m *ControlPlaneMetrics) IncWithdrawError() {
	m.withdrawErrors.Inc()
}
