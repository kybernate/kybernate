package gateway

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics are the Prometheus metrics of the gateway. Every request is
// counted here, never stored in the cluster.
type Metrics struct {
	requests    *prometheus.CounterVec
	queue       *prometheus.HistogramVec
	firstByte   *prometheus.HistogramVec
	activations *prometheus.CounterVec
	activation  *prometheus.HistogramVec
	evictions   *prometheus.CounterVec
}

var latencyBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 3, 5, 7.5, 10, 15, 20, 30, 45, 60, 90, 120, 180, 300, 600}

// NewMetrics creates the metrics and registers them.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kybernate_gateway_requests_total", Help: "Requests by model and HTTP status code.",
		}, []string{"model", "code"}),
		queue: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "kybernate_gateway_queue_seconds", Help: "Time requests waited for a replica.", Buckets: latencyBuckets,
		}, []string{"model", "cold"}),
		firstByte: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "kybernate_gateway_first_byte_seconds", Help: "Time from the arrival of a request to the first byte of its response, for streams the first token.", Buckets: latencyBuckets,
		}, []string{"model", "cold"}),
		activations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kybernate_gateway_activations_total", Help: "Replicas started on demand, by source.",
		}, []string{"model", "source"}),
		activation: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "kybernate_gateway_activation_seconds", Help: "Time from the demand to a ready replica, by source.", Buckets: latencyBuckets,
		}, []string{"model", "source"}),
		evictions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kybernate_gateway_evictions_total", Help: "Replicas ended to free GPUs for another model.",
		}, []string{"model"}),
	}
	reg.MustRegister(m.requests, m.queue, m.firstByte, m.activations, m.activation, m.evictions)
	return m
}

func (m *Metrics) observeRequest(model string, code int, queued, firstByte time.Duration, cold bool) {
	if m == nil {
		return
	}
	c := strconv.FormatBool(cold)
	m.requests.WithLabelValues(model, strconv.Itoa(code)).Inc()
	m.queue.WithLabelValues(model, c).Observe(queued.Seconds())
	if firstByte > 0 {
		m.firstByte.WithLabelValues(model, c).Observe(firstByte.Seconds())
	}
}

func (m *Metrics) observeActivation(model, source string, d time.Duration) {
	if m == nil {
		return
	}
	m.activations.WithLabelValues(model, source).Inc()
	m.activation.WithLabelValues(model, source).Observe(d.Seconds())
}

func (m *Metrics) observeEviction(model string) {
	if m == nil {
		return
	}
	m.evictions.WithLabelValues(model).Inc()
}
