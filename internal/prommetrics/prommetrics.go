// Package prommetrics implements the call domain's Metrics port with the Prometheus client. Every
// metric is named jayantic_call_*; no label ever holds a call ID, a person or text.
package prommetrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/subpathdev/jayantic-call/internal/call"
)

// Registry is the call domain's Metrics port backed by its own Prometheus registry, which also
// serves itself.
type Registry interface {
	call.Metrics
	// Handler serves the registry in the Prometheus text format (GET /metrics).
	Handler() http.Handler
}

const ns = "jayantic_call"

var (
	stageBuckets    = []float64{0.1, 0.2, 0.3, 0.5, 0.75, 1, 1.25, 1.5, 2, 3, 5, 10}
	hangoverBuckets = []float64{0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.8, 1, 1.5, 3}
	stopBuckets     = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5}
	toolBuckets     = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 15}
	durationBuckets = []float64{5, 15, 30, 60, 120, 300, 600, 900, 1200, 1800, 3600}
)

// Option configures New.
type Option func(*metrics)

// WithTools lists the tool names of the catalogue. Their tool_calls series start at zero, and a call
// to any other name is counted as "other", so a model that invents names cannot grow the labels.
func WithTools(names ...call.ToolName) Option {
	return func(m *metrics) {
		for _, n := range names {
			m.tools[n.String()] = true
		}
	}
}

// New returns a Registry with the call metrics and the Go runtime and process collectors.
func New(opts ...Option) Registry {
	r := prometheus.NewRegistry()
	m := &metrics{reg: r, tools: map[string]bool{"other": true}}
	for _, o := range opts {
		o(m)
	}
	f := func(name, help string) prometheus.Opts { return prometheus.Opts{Namespace: ns, Name: name, Help: help} }

	m.active = prometheus.NewGauge(prometheus.GaugeOpts(f("active_calls", "Calls that are open now, including those waiting for a client to resume.")))
	m.started = prometheus.NewCounter(prometheus.CounterOpts(f("calls_started_total", "Calls started (not counting resumptions).")))
	m.resumed = prometheus.NewCounter(prometheus.CounterOpts(f("resumes_total", "Calls taken over again after a connection drop.")))
	m.detached = prometheus.NewCounter(prometheus.CounterOpts(f("connection_drops_total", "Connections that dropped while the call was kept for resumption.")))
	m.ended = prometheus.NewCounterVec(prometheus.CounterOpts(f("calls_ended_total", "Calls ended, by reason.")), []string{"reason"})
	m.duration = prometheus.NewHistogram(prometheus.HistogramOpts{Namespace: ns, Name: "duration_seconds",
		Help: "How long calls lasted.", Buckets: durationBuckets})
	m.turns = prometheus.NewCounter(prometheus.CounterOpts(f("turns_total", "Questions that were transcribed.")))
	m.stage = prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Name: "turn_stage_seconds",
		Help:    "Time from the last voiced frame of a question to a stage of the answer: transcript, first_token, first_synth, first_audio.",
		Buckets: stageBuckets}, []string{"stage"})
	m.hangover = prometheus.NewHistogram(prometheus.HistogramOpts{Namespace: ns, Name: "endpoint_hangover_seconds",
		Help: "Time from the last voiced frame to the client's end-of-speech message.", Buckets: hangoverBuckets})
	m.bargeIns = prometheus.NewCounter(prometheus.CounterOpts(f("bargeins_total", "Interruptions of an answer.")))
	m.bargeStop = prometheus.NewHistogram(prometheus.HistogramOpts{Namespace: ns, Name: "bargein_stop_seconds",
		Help: "Time from the server learning of an interruption to STT, model, TTS and output being stopped.", Buckets: stopBuckets})
	m.renewals = prometheus.NewCounterVec(prometheus.CounterOpts(f("token_renewals_total", "In-band token renewals, by result (ok, refused).")), []string{"result"})
	m.rejected = prometheus.NewCounterVec(prometheus.CounterOpts(f("upgrades_rejected_total", "Connections refused before the WebSocket started, by reason.")), []string{"reason"})
	m.backendErrs = prometheus.NewCounterVec(prometheus.CounterOpts(f("backend_errors_total", "Failed backend requests, by backend (stt, llm, tts) and kind.")), []string{"backend", "kind"})

	m.toolCalls = prometheus.NewCounterVec(prometheus.CounterOpts(f("tool_calls_total", "Tool calls of the model, by tool (catalogue names, else other) and outcome.")), []string{"tool", "outcome"})
	m.toolTime = prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: ns, Name: "tool_seconds",
		Help: "Time a tool call took at the tool server, by tool.", Buckets: toolBuckets}, []string{"tool"})
	m.confirms = prometheus.NewCounterVec(prometheus.CounterOpts(f("confirmations_total", "Spoken confirmations of write tools, by how they ended.")), []string{"result"})

	// Start every series at zero, so rate() and absent() behave from the first scrape.
	for _, s := range call.Stages() {
		if s != call.StageHangover {
			m.stage.WithLabelValues(s.String())
		}
	}
	for _, v := range []string{"ok", "refused"} {
		m.renewals.WithLabelValues(v)
	}
	for _, v := range call.RejectReasons() {
		m.rejected.WithLabelValues(v.String())
	}
	for _, b := range call.Backends() {
		for _, k := range call.ErrorKinds() {
			m.backendErrs.WithLabelValues(b.String(), k.String())
		}
	}

	for t := range m.tools {
		m.toolTime.WithLabelValues(t)
		for _, o := range call.ToolOutcomes() {
			m.toolCalls.WithLabelValues(t, o.String())
		}
	}
	for _, c := range call.ConfirmResults() {
		m.confirms.WithLabelValues(c.String())
	}

	r.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.active, m.started, m.resumed, m.detached, m.ended, m.duration, m.turns, m.stage, m.hangover,
		m.bargeIns, m.bargeStop, m.renewals, m.rejected, m.backendErrs, m.toolCalls, m.toolTime, m.confirms)
	return m
}

type metrics struct {
	reg *prometheus.Registry

	active                            prometheus.Gauge
	started, resumed, detached, turns prometheus.Counter
	bargeIns                          prometheus.Counter
	ended, renewals, rejected         *prometheus.CounterVec
	backendErrs                       *prometheus.CounterVec
	duration, hangover, bargeStop     prometheus.Histogram
	stage                             *prometheus.HistogramVec

	tools               map[string]bool
	toolCalls, confirms *prometheus.CounterVec
	toolTime            *prometheus.HistogramVec
}

func (m *metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

func (m *metrics) CallStarted()  { m.started.Inc(); m.active.Inc() }
func (m *metrics) CallResumed()  { m.resumed.Inc() }
func (m *metrics) CallDetached() { m.detached.Inc() }

// endLabel names an end reason on the metric: "hangup" is the client's bye, "auth_expired" a token
// that ran out; the others keep the domain's names.
func endLabel(r call.EndReason) string {
	switch r {
	case call.EndBye:
		return "hangup"
	case call.EndTokenExpired:
		return "auth_expired"
	}
	return r.String()
}

func (m *metrics) CallEnded(reason call.EndReason, d time.Duration) {
	m.ended.WithLabelValues(endLabel(reason)).Inc()
	m.duration.Observe(d.Seconds())
	m.active.Dec()
}

func (m *metrics) Turn() { m.turns.Inc() }

func (m *metrics) Stage(s call.Stage, d time.Duration) {
	if s == call.StageHangover {
		m.hangover.Observe(d.Seconds())
		return
	}
	m.stage.WithLabelValues(s.String()).Observe(d.Seconds())
}

func (m *metrics) BargeIn(stop time.Duration) {
	m.bargeIns.Inc()
	m.bargeStop.Observe(stop.Seconds())
}

func (m *metrics) TokenRenewal(accepted bool) {
	if accepted {
		m.renewals.WithLabelValues("ok").Inc()
		return
	}
	m.renewals.WithLabelValues("refused").Inc()
}

func (m *metrics) UpgradeRejected(r call.RejectReason) { m.rejected.WithLabelValues(r.String()).Inc() }

func (m *metrics) BackendError(b call.Backend, k call.ErrorKind) {
	m.backendErrs.WithLabelValues(b.String(), k.String()).Inc()
}

func (m *metrics) ToolCall(tool call.ToolName, o call.ToolOutcome, took time.Duration) {
	name := tool.String()
	if !m.tools[name] {
		name = "other"
	}
	m.toolCalls.WithLabelValues(name, o.String()).Inc()
	if took > 0 {
		m.toolTime.WithLabelValues(name).Observe(took.Seconds())
	}
}

func (m *metrics) Confirmation(r call.ConfirmResult) { m.confirms.WithLabelValues(r.String()).Inc() }
