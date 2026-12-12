package httpserver

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
)

type PageSecurity struct {
	CORS    PageCORSConfig   `yaml:"cors"`
	Cookies PageCookieConfig `yaml:"cookies"`
	Headers PageHeaderConfig `yaml:"headers"`
}

type PageCORSConfig struct {
	Origins     []string `yaml:"origins"`
	Methods     []string `yaml:"methods"`
	Headers     []string `yaml:"headers"`
	Expose      []string `yaml:"expose"`
	Credentials bool     `yaml:"credentials"`
	MaxAge      int      `yaml:"max_age"`
}

type PageCookieConfig struct {
	Enabled          bool `yaml:"enabled"`
	RequireHTTPS     bool `yaml:"require_https"`
	AllowCrossOrigin bool `yaml:"allow_cross_origin"`
}

type PageHeaderConfig struct {
	CrossOriginResourcePolicy string `yaml:"cross_origin_resource_policy"`
	FrameOptions              string `yaml:"frame_options"`
}

type securityResult struct {
	AllowedOrigin        string
	AllowCredentials     bool
	AllowMethods         string
	AllowHeaders         string
	ExposeHeaders        string
	MaxAge               int
	AllowRequestCookies  bool
	AllowResponseCookies bool
	IsPreflight          bool
	ResourcePolicy       string
	FrameOptions         string
}

func DefaultPageSecurity() PageSecurity {
	return PageSecurity{
		CORS: PageCORSConfig{
			Methods: []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
			Headers: []string{"content-type", "authorization"},
			MaxAge:  600,
		},
		Cookies: PageCookieConfig{
			Enabled:      true,
			RequireHTTPS: true,
		},
		Headers: PageHeaderConfig{
			CrossOriginResourcePolicy: "same-origin",
		},
	}
}

// Normalize applies fallback values for empty fields once when loading a site.
func (security *PageSecurity) Normalize() {
	defaults := DefaultPageSecurity()
	if len(security.CORS.Methods) == 0 {
		security.CORS.Methods = defaults.CORS.Methods
	}
	if len(security.CORS.Headers) == 0 {
		security.CORS.Headers = defaults.CORS.Headers
	}
	if security.CORS.MaxAge <= 0 {
		security.CORS.MaxAge = defaults.CORS.MaxAge
	}
	if security.Headers.CrossOriginResourcePolicy == "" {
		security.Headers.CrossOriginResourcePolicy = defaults.Headers.CrossOriginResourcePolicy
	}
}

func (security PageSecurity) evaluate(r *http.Request, info RequestInfo) (securityResult, bool) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	crossOrigin := origin != "" && !sameOriginRequest(origin, info)
	cookies := security.Cookies
	allowCookies := cookies.Enabled && (!cookies.RequireHTTPS || info.Scheme == "https") &&
		(!crossOrigin || cookies.AllowCrossOrigin)
	result := securityResult{
		AllowRequestCookies:  allowCookies,
		AllowResponseCookies: allowCookies && (!crossOrigin || security.CORS.Credentials),
		ResourcePolicy:       security.Headers.CrossOriginResourcePolicy,
		FrameOptions:         security.Headers.FrameOptions,
	}
	if origin == "" {
		return result, true
	}
	if crossOrigin && !slices.Contains(security.CORS.Origins, origin) {
		return securityResult{}, false
	}
	cors := security.CORS
	result.AllowedOrigin = origin
	result.AllowCredentials = cors.Credentials
	result.IsPreflight = r.Method == http.MethodOptions && strings.TrimSpace(r.Header.Get("Access-Control-Request-Method")) != ""
	result.AllowMethods = strings.Join(cors.Methods, ", ")
	result.AllowHeaders = strings.Join(cors.Headers, ", ")
	result.ExposeHeaders = strings.Join(cors.Expose, ", ")
	result.MaxAge = cors.MaxAge
	return result, true
}

func sameOriginRequest(origin string, info RequestInfo) bool {
	if origin == "" || info.Host == "" || info.Scheme == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if !strings.EqualFold(parsed.Scheme, info.Scheme) {
		return false
	}
	return strings.EqualFold(parsed.Host, info.Host)
}
