// Package ui renders the read-only hostres status page over the read API.
package ui

import (
	"bytes"
	_ "embed"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
)

//go:embed templates/page.html
var pageTemplateSrc string

//go:embed static/hostres.css
var cssBytes []byte

//go:embed static/hostres.js
var jsBytes []byte

var pageTemplate = sync.OnceValue(func() *template.Template {
	return template.Must(template.New("page").Parse(pageTemplateSrc))
})

type handler struct {
	read http.Handler
	clk  clock.Clock
}

// New returns the read-only UI HTTP handler backed by read and clk. It calls only GET
// /v1/health, /v1/status, /v1/metrics and /v1/summary on read, in process, and never writes.
func New(read http.Handler, clk clock.Clock) http.Handler {
	h := &handler{read: read, clk: clk}
	return http.HandlerFunc(h.serveHTTP)
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'self'; form-action 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
}

func writeErrorPage(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<!doctype html><html><head><title>hostres</title></head><body><p>%s</p></body></html>", html.EscapeString(message))
}

// hasBody reports a non-empty request body, including a chunked body with ContentLength == -1.
func hasBody(r *http.Request) bool {
	if r.Body == nil || r.Body == http.NoBody {
		return false
	}
	if r.ContentLength > 0 {
		return true
	}
	var buf [1]byte
	n, _ := r.Body.Read(buf[:])
	return n > 0
}

// hasEmptyQuerySegment reports a leading, trailing or doubled "&" in a raw query string,
// which url.ParseQuery silently tolerates but this page must reject.
func hasEmptyQuerySegment(raw string) bool {
	for seg := range strings.SplitSeq(raw, "&") {
		if seg == "" {
			return true
		}
	}
	return false
}

// parseIndexQuery strictly validates the GET /ui/ query: absent (default 24h) or exactly
// one period=1h|24h|7d|30d, never empty, repeated, carrying an extra key, or trailing "&".
func parseIndexQuery(u *url.URL) (period string, ok bool) {
	if u.RawQuery == "" {
		if u.ForceQuery {
			return "", false
		}
		return "24h", true
	}
	if hasEmptyQuerySegment(u.RawQuery) {
		return "", false
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q) != 1 {
		return "", false
	}
	vals, has := q["period"]
	if !has || len(vals) != 1 {
		return "", false
	}
	switch vals[0] {
	case "1h", "24h", "7d", "30d":
		return vals[0], true
	default:
		return "", false
	}
}

func (h *handler) serveHTTP(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	switch r.URL.Path {
	case "/ui/":
		if r.Method != http.MethodGet {
			writeErrorPage(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		period, ok := parseIndexQuery(r.URL)
		if !ok {
			writeErrorPage(w, http.StatusBadRequest, "invalid query")
			return
		}
		if hasBody(r) {
			writeErrorPage(w, http.StatusBadRequest, "unexpected request body")
			return
		}
		h.serveIndex(w, r, period)
	case "/ui/static/hostres.css":
		if r.Method != http.MethodGet {
			writeErrorPage(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeErrorPage(w, http.StatusBadRequest, "invalid query")
			return
		}
		if hasBody(r) {
			writeErrorPage(w, http.StatusBadRequest, "unexpected request body")
			return
		}
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cssBytes)
	case "/ui/static/hostres.js":
		if r.Method != http.MethodGet {
			writeErrorPage(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeErrorPage(w, http.StatusBadRequest, "invalid query")
			return
		}
		if hasBody(r) {
			writeErrorPage(w, http.StatusBadRequest, "unexpected request body")
			return
		}
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(jsBytes)
	default:
		writeErrorPage(w, http.StatusNotFound, "not found")
	}
}

// recorder is a minimal http.ResponseWriter that captures an in-process read handler's
// reply, standing in for net/http/httptest in production code (package ui never imports it).
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newRecorder() *recorder { return &recorder{header: make(http.Header)} }

func (rec *recorder) Header() http.Header { return rec.header }

func (rec *recorder) Write(b []byte) (int, error) {
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	return rec.body.Write(b)
}

func (rec *recorder) WriteHeader(status int) { rec.status = status }

func doRead(read http.Handler, r *http.Request, path string) (int, []byte) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, path, nil)
	if err != nil {
		return http.StatusInternalServerError, nil
	}
	rec := newRecorder()
	read.ServeHTTP(rec, req)
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	return rec.status, rec.body.Bytes()
}

func decodeErrorReply(body []byte) (code, msg string, ok bool) {
	v, err := contractv1.Decode("error.schema.json", body)
	if err != nil {
		return "", "", false
	}
	er, ok2 := v.(*contractv1.ErrorReply)
	if !ok2 {
		return "", "", false
	}
	return string(er.Code), er.Message, true
}

func decodeBlock[T any](status int, body []byte, decode func([]byte) (any, error)) (*T, string) {
	if status == http.StatusOK {
		v, err := decode(body)
		if err != nil {
			return nil, unknownFormatMsg
		}
		p, ok := v.(*T)
		if !ok {
			return nil, unknownFormatMsg
		}
		return p, ""
	}
	if code, msg, ok := decodeErrorReply(body); ok {
		return nil, fmt.Sprintf("%d %s: %s", status, code, msg)
	}
	return nil, unknownFormatMsg
}

type statusFetch struct {
	val     *contractv1.Status
	errText string
	errCode string
}

func fetchStatus(read http.Handler, r *http.Request) statusFetch {
	status, body := doRead(read, r, "/v1/status")
	if status == http.StatusOK {
		v, err := contractv1.DecodeLenient("status.schema.json", body)
		if err != nil {
			return statusFetch{errText: unknownFormatMsg}
		}
		p, ok := v.(*contractv1.Status)
		if !ok {
			return statusFetch{errText: unknownFormatMsg}
		}
		return statusFetch{val: p}
	}
	if code, msg, ok := decodeErrorReply(body); ok {
		return statusFetch{errText: fmt.Sprintf("%d %s: %s", status, code, msg), errCode: code}
	}
	return statusFetch{errText: unknownFormatMsg}
}

func (h *handler) serveIndex(w http.ResponseWriter, r *http.Request, period string) {
	now := h.clk.Wall()

	hStatus, hBody := doRead(h.read, r, "/v1/health")
	health, healthErr := decodeBlock[contractv1.Health](hStatus, hBody, func(b []byte) (any, error) {
		return contractv1.Decode("health.schema.json", b)
	})

	st := fetchStatus(h.read, r)

	mStatus, mBody := doRead(h.read, r, "/v1/metrics")
	_, metricsErr := decodeBlock[contractv1.Metrics](mStatus, mBody, func(b []byte) (any, error) {
		return contractv1.Decode("metrics.schema.json", b)
	})

	sumStatus, sumBody := doRead(h.read, r, "/v1/summary?period="+period)
	summary, summaryErr := decodeBlock[contractv1.Summary](sumStatus, sumBody, func(b []byte) (any, error) {
		return contractv1.Decode("summary.schema.json", b)
	})

	instanceFull, startedAgo, startedAtRaw := buildHeaderMeta(health, now)
	leases, leasesMoreN := buildLeases(st.val, now)
	notable, notableRest, notableMoreN := buildNotable(summary, st.val)
	groups, otherGroup := buildGroups(summary)

	data := pageData{
		Period:           period,
		PeriodLinks:      periodLinks(period),
		Headline:         buildHeadline(health, st.val, st.errCode, summary, period),
		HealthError:      healthErr,
		StatusError:      st.errText,
		MetricsError:     metricsErr,
		SummaryError:     summaryErr,
		InstanceFull:     instanceFull,
		StartedAgo:       startedAgo,
		StartedAtRaw:     startedAtRaw,
		Capacity:         buildCapacity(st.val),
		Leases:           leases,
		LeasesMoreN:      leasesMoreN,
		Switches:         buildSwitches(st.val),
		OpenNow:          buildOpenNow(st.val),
		Notable:          notable,
		NotableRest:      notableRest,
		NotableRestN:     len(notableRest),
		NotableMoreN:     notableMoreN,
		IncompleteNotice: buildIncompleteNotice(summary),
		Groups:           groups,
		OtherGroup:       otherGroup,
	}
	if st.val != nil {
		data.HostID = string(st.val.HostID)
		data.Mode = string(st.val.Mode)
		data.ContractVersion = fmt.Sprintf("%d.%d.%d", st.val.ContractVersion.Major, st.val.ContractVersion.Minor, st.val.ContractVersion.Patch)
		data.Now = string(st.val.Now)
		data.BootID = string(st.val.BootID)
	}
	if summary != nil {
		data.HistoryHostWarnings = summary.Host.Warnings
		data.HistoryHostAlerts = summary.Host.Alerts
		data.HistoryTotalLeases = summary.Leases
	}

	var buf bytes.Buffer
	if err := pageTemplate().Execute(&buf, data); err != nil {
		writeErrorPage(w, http.StatusInternalServerError, "failed to render page")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = buf.WriteTo(w)
}

func periodLinks(active string) []periodLink {
	periods := []string{"1h", "24h", "7d", "30d"}
	out := make([]periodLink, 0, len(periods))
	for _, p := range periods {
		out = append(out, periodLink{Label: p, Href: "?period=" + p, Active: p == active})
	}
	return out
}
