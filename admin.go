package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"fmt"
	"html/template"
	"net/http"
	"slices"
	"strings"
	"time"
)

//go:embed admin/*.gohtml
var adminTemplates embed.FS

//go:embed admin/style.css
var adminStylesheet []byte

// The version in its address lets browsers keep the stylesheet until it changes.
var adminStyleVersion = fmt.Sprintf("%x", sha256.Sum256(adminStylesheet))[:16]

func adminTemplate(files ...string) *template.Template {
	layout := template.New("layout.gohtml").Funcs(adminTemplateFuncs)
	return template.Must(layout.ParseFS(adminTemplates, append([]string{"admin/layout.gohtml"}, files...)...))
}

var adminProblemTemplate = adminTemplate("admin/problem.gohtml")

type adminPageData struct {
	ServiceName string
	Available   bool // Report storage is configured.
	Groups      []adminGroup
	Sections    []adminSection // Report collections.
	Section     adminSection
	Back        string // Leads from a report to its list.
	Query       *adminQuery
	Refresh     adminChoice
	Now         time.Time
	StartTime   time.Time
}

// adminGroup is a part of the navigation.
type adminGroup struct {
	Name  string
	Pages []adminSection
}

type adminSection struct {
	collection storeCollection
	Path       string
	Name       string
	ShortName  string // For the navigation.
	Count      int
	Recent     int // In the last 24 hours.
	Unreadable bool
}

// RelatedPath leads to a report, if the page that shows it is enabled. The IDs
// can come from clients, so only valid ones become links.
func (data adminPageData) RelatedPath(id string) string {
	if !data.Available || !reportIDPattern.MatchString(id) {
		return ""
	}
	for _, section := range data.Sections {
		switch {
		case section.collection == crashCollection && strings.HasPrefix(id, "cr-"),
			section.collection == feedbackCollection && strings.HasPrefix(id, "fb-"):
			return section.Path + "/" + id
		case section.collection == netplayCollection && strings.HasPrefix(id, "nr-"):
			return section.Path + "?view=list&q=" + id // These have no page of their own.
		}
	}
	return ""
}

type adminServer struct {
	lobby        *lobbyHandler
	store        *reportStore
	log          *logHistory
	serviceName  string
	groups       []adminGroup
	sections     []adminSection
	usernameHash [32]byte
	passwordHash [32]byte
	mux          *http.ServeMux
}

func newAdminHandler(config applicationConfig, lobby *lobbyHandler) http.Handler {
	admin := &adminServer{
		lobby: lobby, store: config.Store, log: config.Log, serviceName: config.Game.Service.Name, mux: http.NewServeMux(),
		usernameHash: sha256.Sum256([]byte(config.AdminUsername)), passwordHash: sha256.Sum256([]byte(config.AdminPassword)),
	}
	admin.registerPage("", "/admin/", "Overview", admin.overview)
	admin.registerPage("", "/admin/health", "Health", admin.health)
	admin.registerPage("", "/admin/log", "Log", admin.serverLog)
	admin.registerPage("Traffic", "/admin/traffic", "Requests", admin.traffic)
	admin.registerPage("Traffic", "/admin/errors", "Errors", admin.errors)
	admin.registerPage("Traffic", "/admin/missing", "Missing URLs", admin.missing)
	admin.registerPage("Traffic", "/admin/routes", "Routes", admin.routes)
	admin.registerPage("Matchmaking", "/admin/matchmaking", "Queue times", admin.queueTimes)
	admin.registerPage("Matchmaking", "/admin/queues", "Queues", admin.queues)
	admin.registerPage("Matchmaking", "/admin/results", "Match results", admin.matchResults)
	admin.registerPage("Matchmaking", "/admin/hours", "Time of day", admin.hours)
	admin.mux.HandleFunc("GET /admin/", func(w http.ResponseWriter, r *http.Request) {
		admin.pageData(r, adminSection{}).fail(w, http.StatusNotFound, "Page not found")
	})
	admin.mux.HandleFunc("GET /admin/style.css", admin.style)
	features := config.Game.Features
	if features.CrashReports {
		registerAdminCollection(admin, adminCrashes)
	}
	if features.FeedbackReports {
		registerAdminCollection(admin, adminFeedback)
	}
	if features.GameplayMetrics {
		registerAdminCollection(admin, adminGameplay)
	}
	if features.PerformanceMetrics {
		registerAdminCollection(admin, adminPerformance)
	}
	if features.MatchmakingReports {
		registerAdminCollection(admin, adminNetplay)
	}
	return admin
}

func adminHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
}

func (admin *adminServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	adminHeaders(w.Header())
	if !requestIsHTTPS(r) {
		http.Error(w, "Admin requires HTTPS", http.StatusBadRequest)
		return
	}
	w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	// A Basic challenge at /admin would scope credential reuse to / (RFC 7617 §2.2).
	if r.URL.Path == "/admin" {
		if publicReadMethod(w, r) {
			http.Redirect(w, r, "/admin/", http.StatusPermanentRedirect)
		}
		return
	}
	username, password, ok := r.BasicAuth()
	usernameHash := sha256.Sum256([]byte(username))
	passwordHash := sha256.Sum256([]byte(password))
	credentialsMatch := subtle.ConstantTimeCompare(usernameHash[:], admin.usernameHash[:]) & subtle.ConstantTimeCompare(passwordHash[:], admin.passwordHash[:])
	if !ok || len(r.Header.Values("Authorization")) != 1 || credentialsMatch != 1 {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf("Basic realm=%q, charset=\"UTF-8\"", admin.serviceName+" admin"))
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	admin.mux.ServeHTTP(w, r)
}

func (admin *adminServer) pageData(r *http.Request, section adminSection) adminPageData {
	query := newAdminQuery(r)
	return adminPageData{
		ServiceName: admin.serviceName, Available: admin.store != nil,
		Groups: admin.groups, Sections: admin.sections, Section: section, Query: query,
		Refresh: query.choose("refresh", "Refresh", "off", adminOption{"off", "Stop"}, adminOption{"30", "Every 30 s"}),
		Now:     time.Now(), StartTime: serverStartTime,
	}
}

// fail answers with a page that keeps the navigation around the message.
func (page adminPageData) fail(w http.ResponseWriter, status int, message string) {
	nameError(w, message)
	writeHTMLStatus(w, status, adminProblemTemplate, struct {
		adminPageData
		Message string
	}{page, message})
}

// addToNavigation keeps the order of registration, within and between groups.
func (admin *adminServer) addToNavigation(group string, section adminSection) {
	index := slices.IndexFunc(admin.groups, func(known adminGroup) bool { return known.Name == group })
	if index < 0 {
		index = len(admin.groups)
		admin.groups = append(admin.groups, adminGroup{Name: group})
	}
	admin.groups[index].Pages = append(admin.groups[index].Pages, section)
}

// registerPage adds a page about the server, rather than a report collection.
func (admin *adminServer) registerPage(group, path, name string, serve func(http.ResponseWriter, *http.Request, adminPageData)) {
	page := adminSection{Path: path, Name: name, ShortName: name}
	admin.addToNavigation(group, page)
	pattern := path
	if strings.HasSuffix(path, "/") {
		pattern += "{$}"
	}
	admin.mux.HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) {
		serve(w, r, admin.pageData(r, page))
	})
}

func (admin *adminServer) style(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	if r.URL.RawQuery == "v="+adminStyleVersion {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	}
	_, _ = w.Write(adminStylesheet)
}
