package obs

import "github.com/prometheus/client_golang/prometheus"

// HTTPMetrics are the metrics of the public HTTP interface: the request
// middleware, the smart-HTTP handler and the authenticator.
type HTTPMetrics struct {
	// HTTPRequests counts public requests by route template and status code
	// (server).
	HTTPRequests *prometheus.CounterVec
	// HTTPDuration observes how long public requests took, by route
	// template (server).
	HTTPDuration *prometheus.HistogramVec
	// UploadPack counts smart-HTTP requests by outcome (githttp).
	UploadPack *prometheus.CounterVec
	// UploadPackInFlight is the number of upload-pack children running
	// (githttp).
	UploadPackInFlight prometheus.Gauge
	// UploadPackSlots is how many upload-pack children may run at once
	// (githttp); what UploadPackInFlight is compared with.
	UploadPackSlots prometheus.Gauge
	// AuthFailures counts refused authentication attempts by kind (auth).
	AuthFailures *prometheus.CounterVec
	// RenderFallbacks counts READMEs and files shown as plain text because
	// rendering was refused, busy or too slow (web).
	RenderFallbacks *prometheus.CounterVec
}

func (m *Metrics) registerHTTP() {
	m.HTTPRequests = m.counterVec("ghmirror_http_requests_total",
		"Requests on the public port by route template and status code.", "route", "code")
	m.HTTPDuration = m.histogram("ghmirror_http_request_duration_seconds",
		"Duration of requests on the public port by route template.",
		[]float64{0.005, 0.02, 0.1, 0.5, 2, 10, 60, 600, 3600}, "route")
	m.UploadPack = m.counterVec("ghmirror_upload_pack_requests_total",
		"Smart-HTTP requests by outcome (ok, error, canceled, busy, forbidden, unsynced).", "outcome")
	m.UploadPackInFlight = m.gauge("ghmirror_upload_pack_in_flight",
		"Smart-HTTP git children currently running.")
	m.UploadPackSlots = m.gauge("ghmirror_upload_pack_slots",
		"Smart-HTTP git children that may run at once; further requests get 503.")
	m.AuthFailures = m.counterVec("ghmirror_auth_failures_total",
		"Refused authentication attempts by kind (callback, credential, session, csrf, rate_limited).", "kind")
	m.RenderFallbacks = m.counterVec("ghmirror_render_fallbacks_total",
		"READMEs and files shown as plain text because rendering was refused, busy or over its time budget, by kind (markdown, highlight).", "kind")
}

// touchHTTP gives every HTTP metric a sample, for the catalog test.
func (m *Metrics) touchHTTP() {
	m.HTTPRequests.WithLabelValues("/", "200").Inc()
	m.HTTPDuration.WithLabelValues("/").Observe(1)
	m.UploadPack.WithLabelValues("ok").Inc()
	m.UploadPackInFlight.Set(1)
	m.UploadPackSlots.Set(16)
	m.AuthFailures.WithLabelValues("credential").Inc()
	m.RenderFallbacks.WithLabelValues("markdown").Inc()
}
