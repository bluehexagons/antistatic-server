package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const maxAdminRows = 500

//go:embed admin/*.gohtml
var adminTemplates embed.FS

//go:embed admin/style.css
var adminStylesheet []byte

func adminTemplate(files ...string) *template.Template {
	layout := template.New("layout.gohtml").Funcs(adminTemplateFuncs)
	return template.Must(layout.ParseFS(adminTemplates, append([]string{"admin/layout.gohtml"}, files...)...))
}

var (
	adminOverviewTemplate       = adminTemplate("admin/overview.gohtml")
	adminCrashTemplate          = adminTemplate("admin/list.gohtml", "admin/crash.gohtml")
	adminCrashDetailTemplate    = adminTemplate("admin/crash_detail.gohtml")
	adminFeedbackTemplate       = adminTemplate("admin/list.gohtml", "admin/feedback.gohtml")
	adminFeedbackDetailTemplate = adminTemplate("admin/feedback_detail.gohtml")
	adminPerformanceTemplate    = adminTemplate("admin/list.gohtml", "admin/performance.gohtml")
	adminNetplayTemplate        = adminTemplate("admin/list.gohtml", "admin/netplay.gohtml")
)

type adminPageData struct {
	ServiceName string
	Available   bool           // Report storage is configured.
	Pages       []adminSection // Pages about the server itself.
	Sections    []adminSection // Report collections.
	Section     adminSection
	DetailPage  int
	Now         time.Time
	StartTime   time.Time
}

type adminSection struct {
	collection storeCollection
	Path       string
	Name       string
	ShortName  string
	Count      int
}

// Related reports are client-supplied. Only link IDs with enabled detail views.
func (data adminPageData) RelatedPath(id string) string {
	if !reportIDPattern.MatchString(id) {
		return ""
	}
	for _, section := range data.Sections {
		if (section.collection == crashCollection && strings.HasPrefix(id, "cr-")) ||
			(section.collection == feedbackCollection && strings.HasPrefix(id, "fb-")) {
			return section.Path + "/" + id
		}
	}
	return ""
}

type adminServer struct {
	lobby        *lobbyHandler
	store        *reportStore
	serviceName  string
	pages        []adminSection
	sections     []adminSection
	usernameHash [32]byte
	passwordHash [32]byte
	mux          *http.ServeMux
}

func newAdminHandler(config applicationConfig, lobby *lobbyHandler) http.Handler {
	admin := &adminServer{
		lobby: lobby, store: config.Store, serviceName: config.Game.Service.Name, mux: http.NewServeMux(),
		usernameHash: sha256.Sum256([]byte(config.AdminUsername)), passwordHash: sha256.Sum256([]byte(config.AdminPassword)),
	}
	admin.registerPage("/admin/", "Overview", "Overview", admin.overview)
	admin.registerPage("/admin/traffic", "Traffic", "Traffic", admin.traffic)
	admin.registerPage("/admin/missing", "Missing URLs", "404s", admin.missing)
	admin.registerPage("/admin/matchmaking", "Matchmaking", "Matchmaking", admin.matchmaking)
	admin.mux.HandleFunc("GET /admin/style.css", admin.style)
	features := config.Game.Features
	if features.CrashReports {
		registerAdminSection[crashRecord](admin, crashCollection, "Crash reports", "Crashes", adminCrashTemplate, adminCrashDetailTemplate)
	}
	if features.FeedbackReports {
		registerAdminSection[feedbackRecord](admin, feedbackCollection, "Feedback", "Feedback", adminFeedbackTemplate, adminFeedbackDetailTemplate)
	}
	if features.GameplayMetrics {
		registerAdminSection[gameplayRecord](admin, gameplayCollection, "Gameplay samples", "Gameplay", adminGameplayTemplate, nil)
	}
	if features.PerformanceMetrics {
		registerAdminSection[performanceRecord](admin, performanceCollection, "Performance samples", "Performance", adminPerformanceTemplate, nil)
	}
	if features.MatchmakingReports {
		registerAdminSection[netplayRecord](admin, netplayCollection, "Netplay reports", "Netplay", adminNetplayTemplate, nil)
	}
	return admin
}

func adminHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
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

func (admin *adminServer) pageData(section adminSection, page int) adminPageData {
	return adminPageData{
		ServiceName: admin.serviceName, Available: admin.store != nil,
		Pages: admin.pages, Sections: admin.sections, Section: section, DetailPage: page,
		Now: time.Now(), StartTime: serverStartTime,
	}
}

// registerPage adds a page about the server, rather than a report collection.
func (admin *adminServer) registerPage(path, name, shortName string, serve func(http.ResponseWriter, *http.Request, adminPageData)) {
	page := adminSection{Path: path, Name: name, ShortName: shortName}
	admin.pages = append(admin.pages, page)
	pattern := path
	if strings.HasSuffix(path, "/") {
		pattern += "{$}"
	}
	admin.mux.HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) {
		serve(w, r, admin.pageData(page, 0))
	})
}

func (admin *adminServer) overview(w http.ResponseWriter, _ *http.Request, data adminPageData) {
	if admin.store != nil {
		data.Sections = slices.Clone(admin.sections)
		for i := range data.Sections {
			count, err := admin.store.count(data.Sections[i].collection)
			if err != nil {
				adminReadError(w, err)
				return
			}
			data.Sections[i].Count = count
		}
	}
	writeHTML(w, adminOverviewTemplate, data)
}

func (admin *adminServer) style(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	_, _ = w.Write(adminStylesheet)
}

type adminListData[T any] struct {
	adminPageData
	Rows               []T
	First, Last, Total int
	Newer, Older       int
}

func adminPageNumber(r *http.Request) int {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0
	}
	values, ok := query["page"]
	if !ok {
		return 1
	}
	if len(values) != 1 {
		return 0
	}
	page, err := strconv.Atoi(values[0])
	if err != nil || page < 1 {
		return 0
	}
	return page
}

func registerAdminSection[T any, P recordPointer[T]](admin *adminServer, collection storeCollection, name, shortName string, list, detail *template.Template) {
	section := adminSection{collection: collection, Path: "/admin/" + string(collection), Name: name, ShortName: shortName}
	admin.sections = append(admin.sections, section)
	admin.mux.HandleFunc("GET "+section.Path, func(w http.ResponseWriter, r *http.Request) {
		page := adminPageNumber(r)
		if page == 0 {
			http.Error(w, "Invalid page number", http.StatusBadRequest)
			return
		}
		data := adminListData[T]{adminPageData: admin.pageData(section, 0)}
		if admin.store != nil {
			records, err := readRecords[T, P](admin.store, collection)
			if err != nil {
				adminReadError(w, err)
				return
			}
			data.Total = len(records)
			if page > max(1, (data.Total+maxAdminRows-1)/maxAdminRows) {
				http.NotFound(w, r)
				return
			}
			data.First = (page-1)*maxAdminRows + 1
			data.Last = min(data.Total, page*maxAdminRows)
			data.Rows = records[data.Total-data.Last : data.Total-data.First+1]
			slices.Reverse(data.Rows)
			if page > 1 {
				data.Newer = page - 1
			}
			if data.Last < data.Total {
				data.Older = page + 1
			}
		}
		writeHTML(w, list, data)
	})
	if detail == nil {
		return
	}
	admin.mux.HandleFunc("GET "+section.Path+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		if admin.store == nil {
			http.NotFound(w, r)
			return
		}
		records, err := readRecords[T, P](admin.store, collection)
		if err != nil {
			adminReadError(w, err)
			return
		}
		for i := range records {
			if P(&records[i]).header().ID == r.PathValue("id") {
				page := (len(records)-1-i)/maxAdminRows + 1
				writeHTML(w, detail, struct {
					adminPageData
					Record T
				}{admin.pageData(section, page), records[i]})
				return
			}
		}
		http.NotFound(w, r)
	})
}

func adminReadError(w http.ResponseWriter, err error) {
	slog.Error("Stored reports could not be read", "error", err)
	http.Error(w, "Report storage unavailable", http.StatusServiceUnavailable)
}
