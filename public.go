package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

func publicReadMethod(w http.ResponseWriter, r *http.Request) bool {
	if methodAllowed(w, r, http.MethodGet, http.MethodHead) {
		return true
	}
	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	return false
}

// staticPublicHandler serves a file built into the server. Its address stays the
// same between releases, so browsers check it for changes on each visit.
func staticPublicHandler(contentType string, content []byte) http.HandlerFunc {
	etag := fmt.Sprintf(`"%x"`, sha256.Sum256(content))
	return func(w http.ResponseWriter, r *http.Request) {
		if !publicReadMethod(w, r) {
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", etag)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(content))
	}
}

// Let crawlers read the landing page's noindex directive while keeping service
// routes out of the crawl. A blanket disallow would hide that directive too.
var robotsHandler = staticPublicHandler("text/plain; charset=utf-8", []byte("User-agent: *\nDisallow: /\nAllow: /$\n"))

// Deployment builds stamp this once. Restarting an old binary must never
// renew a stale contact.
var securityBuildTime string

const securityTextPath = "/.well-known/security.txt"

type securityTextConfig struct {
	Contact   string
	Expires   time.Time
	Canonical string
	Policy    string
}

func parseSecurityTextConfig(contact, expires, canonical, policy string) (securityTextConfig, error) {
	config := securityTextConfig{
		Contact:   strings.TrimSpace(contact),
		Canonical: strings.TrimSpace(canonical),
		Policy:    strings.TrimSpace(policy),
	}
	expires = strings.TrimSpace(expires)
	switch expires {
	case "":
	case "build+180d":
		built, err := time.Parse(time.RFC3339, securityBuildTime)
		if err != nil {
			return config, errors.New("ANTISTATIC_SECURITY_EXPIRES=build+180d requires a build stamped with main.securityBuildTime")
		}
		config.Expires = built.UTC().Add(180 * 24 * time.Hour)
	default:
		parsed, err := time.Parse(time.RFC3339, expires)
		if err != nil {
			return config, errors.New("ANTISTATIC_SECURITY_EXPIRES must be an RFC 3339 timestamp or build+180d")
		}
		config.Expires = parsed.UTC()
	}
	return config, config.validate()
}

// Only a single URI can appear on each line of security.txt.
func securityURI(raw string) *url.URL {
	if len(raw) > 2048 || strings.IndexFunc(raw, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return nil
	}
	if _, err = url.QueryUnescape(u.RawQuery); err != nil {
		return nil
	}
	if u.Scheme == "https" && u.Hostname() != "" {
		return u
	}
	if u.Scheme == "mailto" && u.Fragment == "" {
		address, err := url.PathUnescape(u.Opaque)
		if parsed, parseErr := mail.ParseAddress(address); err == nil && parseErr == nil && parsed.Address == address {
			return u
		}
	}
	return nil
}

func (config securityTextConfig) validate() error {
	if config == (securityTextConfig{}) {
		return nil
	}
	if config.Contact == "" || config.Expires.IsZero() {
		return errors.New("ANTISTATIC_SECURITY_CONTACT and ANTISTATIC_SECURITY_EXPIRES must both be configured")
	}
	if securityURI(config.Contact) == nil {
		return errors.New("ANTISTATIC_SECURITY_CONTACT must be an HTTPS contact URL or mailto address")
	}
	if config.Canonical != "" {
		u := securityURI(config.Canonical)
		if u == nil || u.Scheme != "https" || u.EscapedPath() != securityTextPath || u.ForceQuery || u.RawQuery != "" || strings.Contains(config.Canonical, "#") {
			return errors.New("ANTISTATIC_SECURITY_CANONICAL must be an HTTPS URL ending in " + securityTextPath)
		}
	}
	if config.Policy != "" {
		if u := securityURI(config.Policy); u == nil || u.Scheme != "https" {
			return errors.New("ANTISTATIC_SECURITY_POLICY must be an HTTPS URL")
		}
	}
	return nil
}

// Warn once even if the server stays up for the entire validity period.
func (config securityTextConfig) warnBeforeExpiry(now time.Time) *time.Timer {
	if config.Contact == "" || config.expired(now) {
		return nil
	}
	warn := func() {
		slog.Warn("security.txt expires within 30 days; verify the contact and renew the deployment", "expires", config.Expires)
	}
	delay := config.Expires.Sub(now) - 30*24*time.Hour
	if delay <= 0 {
		warn()
		return nil
	}
	return time.AfterFunc(delay, warn)
}

// expired reports whether the operator let a configured date pass. That only
// withdraws the document: it happens to a running server, and a restart months
// later must not take matchmaking down over it.
func (config securityTextConfig) expired(now time.Time) bool {
	return config.Contact != "" && !config.Expires.After(now)
}

func (config securityTextConfig) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// Never cache a redirect or a document beyond its operator-selected expiry.
	w.Header().Set("Cache-Control", "no-store")
	if !publicReadMethod(w, r) {
		return
	}
	if config.Contact == "" || config.expired(time.Now()) {
		http.NotFound(w, r)
		return
	}
	if !requestIsHTTPS(r) {
		http.Error(w, "HTTPS required", http.StatusUpgradeRequired)
		return
	}
	if r.URL.Path == "/security.txt" {
		http.Redirect(w, r, securityTextPath, http.StatusTemporaryRedirect)
		return
	}
	content := fmt.Sprintf("Contact: %s\nExpires: %s\n", config.Contact, config.Expires.UTC().Format(time.RFC3339))
	if config.Canonical != "" {
		content += "Canonical: " + config.Canonical + "\n"
	}
	if config.Policy != "" {
		content += "Policy: " + config.Policy + "\n"
	}
	content += "Preferred-Languages: en\n"
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(content))
	}
}
