package httpserver

import (
	"net/http"
	"strconv"
	"strings"
)

// ApplySecurity handles preflight and origin checks and wraps an allowed response.
func ApplySecurity(w http.ResponseWriter, r *http.Request, policy PageSecurity) (http.ResponseWriter, bool) {
	security, allowed := policy.evaluate(r, RequestInfoFromRequest(r))
	if !allowed {
		Error(w, r, "cors origin is not allowed", http.StatusForbidden)
		return nil, false
	}
	if security.IsPreflight {
		if !headerListContains(security.AllowMethods, r.Header.Get("Access-Control-Request-Method")) {
			Error(w, r, "cors preflight rejected", http.StatusForbidden)
			return nil, false
		}
		for raw := range strings.SplitSeq(r.Header.Get("Access-Control-Request-Headers"), ",") {
			field := strings.TrimSpace(raw)
			if field != "" && !headerListContains(security.AllowHeaders, field) {
				Error(w, r, "cors preflight rejected", http.StatusForbidden)
				return nil, false
			}
		}
	}
	return security.apply(w, r)
}

// ApplyPreviewSecurity supplies the browser policy for the local development server.
func ApplyPreviewSecurity(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, bool) {
	security := securityResult{AllowRequestCookies: true, AllowResponseCookies: true}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" && !sameOriginRequest(origin, RequestInfoFromRequest(r)) {
		if isWebSocketUpgrade(r) {
			Error(w, r, "websocket origin is not allowed", http.StatusForbidden)
			return nil, false
		}
		security.AllowRequestCookies = false
		security.AllowedOrigin = "*"
		if method := r.Header.Get("Access-Control-Request-Method"); r.Method == http.MethodOptions && method != "" {
			security.IsPreflight = true
			security.AllowMethods = method
			security.AllowHeaders = r.Header.Get("Access-Control-Request-Headers")
		}
	}
	return security.apply(w, r)
}

func (security securityResult) apply(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, bool) {
	if security.IsPreflight {
		AddVaryHeader(w.Header(), "Access-Control-Request-Method")
		AddVaryHeader(w.Header(), "Access-Control-Request-Headers")
		writeSecurityHeaders(w.Header(), security)
		w.WriteHeader(http.StatusNoContent)
		return nil, false
	}
	if !security.AllowRequestCookies {
		r.Header.Del("Cookie")
	}
	if isWebSocketUpgrade(r) {
		// The upgrader copies headers before hijacking the connection.
		writeSecurityHeaders(w.Header(), security)
	}
	return &securityResponseWriter{ResponseWriter: w, security: security}, true
}

func isWebSocketUpgrade(req *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(req.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, value := range req.Header.Values("Connection") {
		if headerListContains(value, "Upgrade") {
			return true
		}
	}
	return false
}

type securityResponseWriter struct {
	http.ResponseWriter
	security securityResult
	wrote    bool
}

func (w *securityResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *securityResponseWriter) WriteHeader(statusCode int) {
	if w.wrote {
		return
	}
	w.wrote = statusCode >= 200 || statusCode == http.StatusSwitchingProtocols
	headers := w.Header()
	writeSecurityHeaders(headers, w.security)
	if !w.security.AllowResponseCookies {
		headers.Del("Set-Cookie")
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *securityResponseWriter) Write(data []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (w *securityResponseWriter) FlushError() error {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func writeSecurityHeaders(headers http.Header, security securityResult) {
	AddVaryHeader(headers, "Origin")
	if security.AllowedOrigin != "" && headers.Get("Access-Control-Allow-Origin") == "" {
		headers.Set("Access-Control-Allow-Origin", security.AllowedOrigin)
		if security.AllowMethods != "" {
			headers.Set("Access-Control-Allow-Methods", security.AllowMethods)
		}
		if security.AllowHeaders != "" {
			headers.Set("Access-Control-Allow-Headers", security.AllowHeaders)
		}
		if security.ExposeHeaders != "" {
			headers.Set("Access-Control-Expose-Headers", security.ExposeHeaders)
		}
		if security.MaxAge > 0 {
			headers.Set("Access-Control-Max-Age", strconv.Itoa(security.MaxAge))
		}
		if security.AllowCredentials {
			headers.Set("Access-Control-Allow-Credentials", "true")
		}
	}
	if security.ResourcePolicy != "" && headers.Get("Cross-Origin-Resource-Policy") == "" {
		headers.Set("Cross-Origin-Resource-Policy", security.ResourcePolicy)
	}
	if security.FrameOptions != "" && headers.Get("X-Frame-Options") == "" {
		headers.Set("X-Frame-Options", security.FrameOptions)
	}
}

func headerListContains(list, wanted string) bool {
	for v := range strings.SplitSeq(list, ",") {
		if strings.EqualFold(strings.TrimSpace(v), wanted) {
			return true
		}
	}
	return false
}

// AddVaryHeader adds a request field once, preserving existing cache dimensions.
func AddVaryHeader(headers http.Header, value string) {
	for _, item := range headers.Values("Vary") {
		for part := range strings.SplitSeq(item, ",") {
			if token := strings.TrimSpace(part); token == "*" || strings.EqualFold(token, value) {
				return
			}
		}
	}
	headers.Add("Vary", value)
}
