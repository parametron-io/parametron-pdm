package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"parametron/internal/pdm/model"
)

type requestIDContextKey struct{}
type requestLogInfoContextKey struct{}

type requestLogInfo struct {
	userID int64
}

func requestLogInfoFromContext(ctx context.Context) *requestLogInfo {
	info, _ := ctx.Value(requestLogInfoContextKey{}).(*requestLogInfo)
	return info
}

const (
	requestIDHeader       = "X-Request-ID"
	defaultRateLimitBurst = 60
	rateLimiterMaxBuckets = 4096
	rateLimiterStaleAfter = 10 * time.Minute
)

func requestIDFromRequest(r *http.Request) string {
	value, _ := r.Context().Value(requestIDContextKey{}).(string)
	return value
}

func (h *Handler) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := strings.TrimSpace(r.Header.Get(requestIDHeader))
		if !validRequestID(requestID) {
			requestID = generateRequestID()
		}
		w.Header().Set(requestIDHeader, requestID)
		ctx := context.WithValue(r.Context(), requestIDContextKey{}, requestID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func validRequestID(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '.' || char == '_' || char == '-' {
			continue
		}
		return false
	}
	return true
}

func generateRequestID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "req-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return "req-" + hex.EncodeToString(buf)
}

type observingResponseWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (w *observingResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *observingResponseWriter) Write(payload []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	written, err := w.ResponseWriter.Write(payload)
	w.bytes += int64(written)
	return written, err
}

func (w *observingResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *observingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (h *Handler) withObserve(next http.Handler, routeResolver func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		route := routeResolver(r)
		h.metrics.begin()
		observer := &observingResponseWriter{ResponseWriter: w}
		logInfo := &requestLogInfo{}
		next.ServeHTTP(observer, r.WithContext(context.WithValue(r.Context(), requestLogInfoContextKey{}, logInfo)))
		if !observer.wroteHeader {
			observer.status = http.StatusOK
		}
		duration := time.Since(start)
		h.metrics.end(r.Method, route, observer.status, duration)
		clientIP := requestClientIP(r)
		attrs := []any{
			"request_id", requestIDFromRequest(r),
			"method", r.Method,
			"route", route,
			"status", observer.status,
			"duration_ms", float64(duration.Microseconds()) / 1000.0,
			"bytes", observer.bytes,
			"remote_ip", clientIP,
		}
		if logInfo.userID > 0 {
			attrs = append(attrs, "user_id", logInfo.userID)
		}
		h.logger.Info("http request", attrs...)
	})
}

func (h *Handler) withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				h.logger.Error("http handler panic recovered",
					"request_id", requestIDFromRequest(r),
					"method", r.Method,
					"route", r.Pattern,
				)
				writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func isObjectUploadRequest(r *http.Request) bool {
	if r.Method != http.MethodPut {
		return false
	}
	if !strings.HasPrefix(r.URL.Path, "/api/v1/objects/") {
		return false
	}
	digest := strings.TrimPrefix(r.URL.Path, "/api/v1/objects/")
	return digest != "" && !strings.Contains(digest, "/")
}

func (h *Handler) withBodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isObjectUploadRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		limit := h.maxRequestBodyBytes
		if limit <= 0 {
			limit = maxRequestBodyBytes
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/setup" {
			limit = 2 << 20
		}
		if r.Method == http.MethodPut && r.URL.Path == "/api/v1/admin/settings/logo" {
			limit = 2 << 20
		}
		if r.ContentLength > limit {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds configured limit")
			return
		}
		if r.Body != nil {
			r.Body = &boundedReadCloser{reader: io.LimitReader(r.Body, limit), closer: r.Body}
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		_, allowed := h.allowedOrigins[origin]
		if !h.allowAllOrigins && !allowed {
			writeError(w, http.StatusForbidden, "cors_origin_not_allowed", "request origin is not allowed")
			return
		}
		w.Header().Add("Vary", "Origin")
		if h.allowAllOrigins {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		} else {
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Request-ID")
		w.Header().Set("Access-Control-Expose-Headers", requestIDHeader)
		w.Header().Set("Access-Control-Max-Age", "600")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) withRateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.rateLimiter == nil || h.rateLimiter.disabled() {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/healthz", "/readyz", "/metrics":
				next.ServeHTTP(w, r)
				return
			}
		}
		clientIP := requestClientIP(r)
		if !h.rateLimiter.allow(clientIP, time.Now()) {
			w.Header().Set("Retry-After", "60")
			writeError(w, http.StatusTooManyRequests, "rate_limited", "rate limit exceeded")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type boundedReadCloser struct {
	reader io.Reader
	closer io.Closer
}

func (b *boundedReadCloser) Read(payload []byte) (int, error) { return b.reader.Read(payload) }
func (b *boundedReadCloser) Close() error                     { return b.closer.Close() }

func requestClientIP(r *http.Request) string {
	address := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	if address == "" {
		return "unknown"
	}
	return address
}

type rateBucket struct {
	tokens   float64
	lastSeen time.Time
}

type rateLimiter struct {
	mu        sync.Mutex
	rpm       float64
	burst     float64
	buckets   map[string]*rateBucket
	lastPrune time.Time
}

func newRateLimiter(perMinute, burst int) *rateLimiter {
	if perMinute <= 0 {
		return nil
	}
	if burst <= 0 {
		burst = defaultRateLimitBurst
	}
	return &rateLimiter{
		rpm: float64(perMinute), burst: float64(burst),
		buckets: map[string]*rateBucket{},
	}
}

func (l *rateLimiter) disabled() bool { return l == nil || l.rpm <= 0 }

func (l *rateLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastPrune.IsZero() || now.Sub(l.lastPrune) > time.Minute {
		for bucketKey, bucket := range l.buckets {
			if now.Sub(bucket.lastSeen) > rateLimiterStaleAfter {
				delete(l.buckets, bucketKey)
			}
		}
		l.lastPrune = now
		if len(l.buckets) >= rateLimiterMaxBuckets {
			// Bound memory deterministically under abusive unique-key traffic.
			return false
		}
	}
	bucket, ok := l.buckets[key]
	if !ok {
		bucket = &rateBucket{tokens: l.burst, lastSeen: now}
		l.buckets[key] = bucket
	}
	elapsed := now.Sub(bucket.lastSeen).Seconds()
	if elapsed > 0 {
		bucket.tokens += elapsed * (l.rpm / 60.0)
		if bucket.tokens > l.burst {
			bucket.tokens = l.burst
		}
	}
	bucket.lastSeen = now
	if bucket.tokens < 1 {
		return false
	}
	bucket.tokens--
	return true
}

type httpMetricKey struct {
	method string
	route  string
	status string
}

type httpMetricDurationKey struct {
	method string
	route  string
}

type httpMetrics struct {
	mu            sync.Mutex
	inFlight      int64
	requests      map[httpMetricKey]int64
	durationSum   map[httpMetricDurationKey]float64
	durationCount map[httpMetricDurationKey]int64
}

func newHTTPMetrics() *httpMetrics {
	return &httpMetrics{
		requests:      map[httpMetricKey]int64{},
		durationSum:   map[httpMetricDurationKey]float64{},
		durationCount: map[httpMetricDurationKey]int64{},
	}
}

func (m *httpMetrics) begin() {
	m.mu.Lock()
	m.inFlight++
	m.mu.Unlock()
}

func (m *httpMetrics) end(method, route string, status int, duration time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inFlight > 0 {
		m.inFlight--
	}
	key := httpMetricKey{method: method, route: route, status: strconv.Itoa(status)}
	m.requests[key]++
	durationKey := httpMetricDurationKey{method: method, route: route}
	m.durationSum[durationKey] += duration.Seconds()
	m.durationCount[durationKey]++
}

func (h *Handler) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	checks := map[string]string{}
	ready := true
	if h.readiness != nil {
		if err := h.readiness(ctx); err != nil {
			ready = false
			checks["dependencies"] = "failed"
		} else {
			checks["dependencies"] = "ok"
		}
	} else if h.db != nil {
		if err := h.db.PingContext(ctx); err != nil {
			ready = false
			checks["database"] = "failed"
		} else {
			checks["database"] = "ok"
		}
	} else {
		ready = false
		checks["database"] = "unavailable"
	}
	status := http.StatusOK
	statusText := "ready"
	if !ready {
		status = http.StatusServiceUnavailable
		statusText = "not_ready"
	}
	writeJSON(w, status, map[string]any{
		"status": statusText, "service": "parametron-pdm", "version": Version, "checks": checks,
	})
}

func prometheusLabel(value string) string {
	replacer := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n")
	return replacer.Replace(value)
}

func (h *Handler) metricsHandler(w http.ResponseWriter, r *http.Request) {
	snapshot := model.OperationalMetrics{}
	if h.service != nil {
		if loaded, err := h.service.GetOperationalMetrics(r.Context()); err == nil {
			snapshot = loaded
		}
	} else if h.db != nil && h.db.PingContext(r.Context()) == nil {
		snapshot.DatabaseReady = true
	}
	var builder strings.Builder
	builder.WriteString("# HELP parametron_pdm_build_info Build information.\n")
	builder.WriteString("# TYPE parametron_pdm_build_info gauge\n")
	fmt.Fprintf(&builder, "parametron_pdm_build_info{version=\"%s\"} 1\n", prometheusLabel(Version))
	builder.WriteString("# HELP parametron_pdm_http_in_flight Current in-flight HTTP requests.\n")
	builder.WriteString("# TYPE parametron_pdm_http_in_flight gauge\n")
	h.metrics.mu.Lock()
	inFlight := h.metrics.inFlight
	requestKeys := make([]httpMetricKey, 0, len(h.metrics.requests))
	for key := range h.metrics.requests {
		requestKeys = append(requestKeys, key)
	}
	sort.Slice(requestKeys, func(i, j int) bool {
		if requestKeys[i].method != requestKeys[j].method {
			return requestKeys[i].method < requestKeys[j].method
		}
		if requestKeys[i].route != requestKeys[j].route {
			return requestKeys[i].route < requestKeys[j].route
		}
		return requestKeys[i].status < requestKeys[j].status
	})
	durationKeys := make([]httpMetricDurationKey, 0, len(h.metrics.durationCount))
	for key := range h.metrics.durationCount {
		durationKeys = append(durationKeys, key)
	}
	sort.Slice(durationKeys, func(i, j int) bool {
		if durationKeys[i].method != durationKeys[j].method {
			return durationKeys[i].method < durationKeys[j].method
		}
		return durationKeys[i].route < durationKeys[j].route
	})
	requestCounts := make([]int64, len(requestKeys))
	for i, key := range requestKeys {
		requestCounts[i] = h.metrics.requests[key]
	}
	durationSums := make([]float64, len(durationKeys))
	durationCounts := make([]int64, len(durationKeys))
	for i, key := range durationKeys {
		durationSums[i] = h.metrics.durationSum[key]
		durationCounts[i] = h.metrics.durationCount[key]
	}
	h.metrics.mu.Unlock()
	fmt.Fprintf(&builder, "parametron_pdm_http_in_flight %d\n", inFlight)
	builder.WriteString("# HELP parametron_pdm_http_requests_total Total HTTP requests by method, route, and status.\n")
	builder.WriteString("# TYPE parametron_pdm_http_requests_total counter\n")
	for i, key := range requestKeys {
		fmt.Fprintf(&builder, "parametron_pdm_http_requests_total{method=\"%s\",route=\"%s\",status=\"%s\"} %d\n",
			prometheusLabel(key.method), prometheusLabel(key.route), prometheusLabel(key.status), requestCounts[i])
	}
	builder.WriteString("# HELP parametron_pdm_http_request_duration_seconds_sum Total time serving HTTP requests.\n")
	builder.WriteString("# TYPE parametron_pdm_http_request_duration_seconds_sum counter\n")
	for i, key := range durationKeys {
		fmt.Fprintf(&builder, "parametron_pdm_http_request_duration_seconds_sum{method=\"%s\",route=\"%s\"} %.6f\n",
			prometheusLabel(key.method), prometheusLabel(key.route), durationSums[i])
	}
	builder.WriteString("# HELP parametron_pdm_http_request_duration_seconds_count Number of served HTTP requests.\n")
	builder.WriteString("# TYPE parametron_pdm_http_request_duration_seconds_count counter\n")
	for i, key := range durationKeys {
		fmt.Fprintf(&builder, "parametron_pdm_http_request_duration_seconds_count{method=\"%s\",route=\"%s\"} %d\n",
			prometheusLabel(key.method), prometheusLabel(key.route), durationCounts[i])
	}
	writeGauge := func(name string, value any, help string) {
		builder.WriteString("# HELP " + name + " " + help + "\n")
		builder.WriteString("# TYPE " + name + " gauge\n")
		fmt.Fprintf(&builder, "%s %v\n", name, value)
	}
	databaseReady := 0
	if snapshot.DatabaseReady {
		databaseReady = 1
	}
	writeGauge("parametron_pdm_storage_database_ready", databaseReady, "Whether the PDM database is reachable.")
	writeGauge("parametron_pdm_storage_projects", snapshot.Projects, "Number of projects.")
	writeGauge("parametron_pdm_storage_repositories", snapshot.Repositories, "Number of repositories.")
	writeGauge("parametron_pdm_storage_checkin_intents_prepared", snapshot.PreparedCheckinIntents, "Prepared check-in intents awaiting recovery.")
	writeGauge("parametron_pdm_storage_quota_reservations", snapshot.StorageQuotaReservations, "Active storage quota reservations.")
	lastRestoreSeconds := int64(0)
	if snapshot.LastRestoreCompletedAt != nil {
		if parsed, err := time.Parse(time.RFC3339Nano, *snapshot.LastRestoreCompletedAt); err == nil {
			lastRestoreSeconds = parsed.Unix()
		}
	}
	writeGauge("parametron_pdm_backup_last_restore_timestamp_seconds", lastRestoreSeconds, "Unix timestamp of the last restore.completed audit event (0 when none).")
	writeGauge("parametron_pdm_locks_active", snapshot.LocksActive, "Active repository locks.")
	writeGauge("parametron_pdm_locks_expired", snapshot.LocksExpired, "Expired repository locks.")
	writeGauge("parametron_pdm_jobs_queued", snapshot.JobsQueued, "Queued jobs.")
	writeGauge("parametron_pdm_jobs_running", snapshot.JobsRunning, "Running jobs.")
	writeGauge("parametron_pdm_jobs_passed", snapshot.JobsPassed, "Passed jobs.")
	writeGauge("parametron_pdm_jobs_failed", snapshot.JobsFailed, "Failed jobs.")
	writeGauge("parametron_pdm_jobs_canceled", snapshot.JobsCanceled, "Canceled jobs.")
	writeGauge("parametron_pdm_notification_outbox_pending", snapshot.NotificationOutboxPending, "Pending notification outbox rows.")
	writeGauge("parametron_pdm_notification_outbox_dispatched", snapshot.NotificationOutboxDispatched, "Dispatched notification outbox rows.")
	writeGauge("parametron_pdm_notification_outbox_failed", snapshot.NotificationOutboxFailed, "Failed notification outbox rows.")
	writeGauge("parametron_pdm_notification_deliveries_pending", snapshot.NotificationDeliveriesPending, "Pending external notification deliveries.")
	writeGauge("parametron_pdm_notification_deliveries_delivered", snapshot.NotificationDeliveriesDelivered, "Delivered external notification deliveries.")
	writeGauge("parametron_pdm_notification_deliveries_failed", snapshot.NotificationDeliveriesFailed, "Failed external notification deliveries.")
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(builder.String()))
}
