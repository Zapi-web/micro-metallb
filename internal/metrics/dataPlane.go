package metrics

import (
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/zapi-web/micro-metallb/internal/domain"
)

type StatsProvider interface {
	Stats() (domain.DataPlaneStats, error)
}

type DataPlaneCollector struct {
	stats StatsProvider

	rx        *prometheus.Desc
	ctHit     *prometheus.Desc
	newFlow   *prometheus.Desc
	tx        *prometheus.Desc
	noSvc     *prometheus.Desc
	snatFail  *prometheus.Desc
	frag      *prometheus.Desc
	fibFail   *prometheus.Desc
	localPass *prometheus.Desc
	errors    prometheus.Counter
}

var _ prometheus.Collector = (*DataPlaneCollector)(nil)

func NewDataPlaneCollector(stats StatsProvider) *DataPlaneCollector {
	desc := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc("microlb_datapath_"+name, help, nil, nil)
	}

	return &DataPlaneCollector{
		stats:     stats,
		rx:        desc("rx_packets_total", "TCP/UDP packets that reached the data-plane parser."),
		ctHit:     desc("ct_hit_total", "Packets that matched an existing conntrack entry."),
		newFlow:   desc("new_flow_total", "New flows created in conntrack."),
		tx:        desc("tx_total", "Packets for which the XDP program returned XDP_TX (decision, not confirmed delivery)."),
		noSvc:     desc("no_svc_total", "TCP/UDP packets that did not match any configured service."),
		snatFail:  desc("snat_fail_total", "New flows dropped because no SNAT port could be allocated."),
		frag:      desc("frag_total", "Fragmented packets passed through without NAT."),
		fibFail:   desc("fib_fail_total", "Packets passed to the stack because no usable FIB route was found."),
		localPass: desc("local_pass_total", "Packets passed to the stack for a local/non-ingress route."),
		errors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "microlb_datapath_stats_errors_total",
			Help: "Errors encountered while reading data-plane statistics.",
		}),
	}
}

func (c *DataPlaneCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.rx
	ch <- c.ctHit
	ch <- c.newFlow
	ch <- c.tx
	ch <- c.noSvc
	ch <- c.snatFail
	ch <- c.frag
	ch <- c.fibFail
	ch <- c.localPass
	c.errors.Describe(ch)
}

func (c *DataPlaneCollector) Collect(ch chan<- prometheus.Metric) {
	stats, err := c.stats.Stats()
	if err != nil {
		slog.Error("failed to read data-plane stats", "err", err)
		c.errors.Inc()
		c.errors.Collect(ch)
		return
	}

	ch <- prometheus.MustNewConstMetric(c.rx, prometheus.CounterValue, float64(stats.Rx))
	ch <- prometheus.MustNewConstMetric(c.ctHit, prometheus.CounterValue, float64(stats.CtHit))
	ch <- prometheus.MustNewConstMetric(c.newFlow, prometheus.CounterValue, float64(stats.NewFlow))
	ch <- prometheus.MustNewConstMetric(c.tx, prometheus.CounterValue, float64(stats.Tx))
	ch <- prometheus.MustNewConstMetric(c.noSvc, prometheus.CounterValue, float64(stats.NoSvc))
	ch <- prometheus.MustNewConstMetric(c.snatFail, prometheus.CounterValue, float64(stats.SnatFail))
	ch <- prometheus.MustNewConstMetric(c.frag, prometheus.CounterValue, float64(stats.Frag))
	ch <- prometheus.MustNewConstMetric(c.fibFail, prometheus.CounterValue, float64(stats.FibFail))
	ch <- prometheus.MustNewConstMetric(c.localPass, prometheus.CounterValue, float64(stats.LocalPass))
	c.errors.Collect(ch)
}
