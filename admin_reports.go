package main

import (
	"cmp"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var (
	adminSummaryTemplate        = adminTemplate("admin/listing.gohtml", "admin/chart.gohtml", "admin/summary.gohtml")
	adminCrashTemplate          = adminTemplate("admin/listing.gohtml", "admin/list.gohtml", "admin/crash.gohtml")
	adminCrashDetailTemplate    = adminTemplate("admin/detail.gohtml", "admin/crash_detail.gohtml")
	adminFeedbackTemplate       = adminTemplate("admin/listing.gohtml", "admin/list.gohtml", "admin/feedback.gohtml")
	adminFeedbackDetailTemplate = adminTemplate("admin/detail.gohtml", "admin/feedback_detail.gohtml")
	adminPerformanceTemplate    = adminTemplate("admin/listing.gohtml", "admin/list.gohtml", "admin/performance.gohtml")
	adminNetplayTemplate        = adminTemplate("admin/listing.gohtml", "admin/list.gohtml", "admin/netplay.gohtml")
)

const adminBreakdownRows = 5 // The rest unfold on request.

// adminCollection says how the admin pages present a report collection.
type adminCollection[T any] struct {
	collection   storeCollection
	name         string
	shortName    string
	opensAsList  bool // Rather than as a summary.
	fields       []adminField[T]
	measure      adminMeasure[T]
	text         func(T) []string // What a filter searches besides the ID and fields.
	list, detail *template.Template
}

// adminField is a value that reports have in common. The summary counts them,
// and key:value filters by one.
type adminField[T any] struct {
	Key, Name  string
	Value      func(T) string
	wide       bool // Has long values.
	unmeasured bool
}

// adminMeasure sums up a number that reports have, for example as its median.
type adminMeasure[T any] struct {
	Name  string
	Label string                  // Heads a narrow column.
	value func(T) (float64, bool) // False if a report does not have it.
	sumUp func([]float64) string
}

var adminCrashes = adminCollection[crashRecord]{
	collection: crashCollection, name: "Crash reports", shortName: "Crashes",
	fields: []adminField[crashRecord]{
		{Key: "reason", Name: "Reason", Value: func(r crashRecord) string { return r.ReasonCode }},
		{Key: "frame", Name: "Top frame", wide: true, Value: func(r crashRecord) string {
			if len(r.Symbols) == 0 {
				return ""
			}
			return r.Symbols[0]
		}},
		{Key: "platform", Name: "Platform", Value: func(r crashRecord) string { return r.Platform }},
		{Key: "arch", Name: "Architecture", Value: func(r crashRecord) string { return r.Arch }},
	},
	text: func(r crashRecord) []string { return r.Symbols },
	list: adminCrashTemplate, detail: adminCrashDetailTemplate,
}

var adminFeedback = adminCollection[feedbackRecord]{
	collection: feedbackCollection, name: "Feedback", shortName: "Feedback", opensAsList: true,
	fields: []adminField[feedbackRecord]{
		{Key: "category", Name: "Category", Value: func(r feedbackRecord) string { return r.Category }},
	},
	text: func(r feedbackRecord) []string { return []string{r.Subject, r.Body, r.RelatedReportID} },
	list: adminFeedbackTemplate, detail: adminFeedbackDetailTemplate,
}

var adminPerformance = adminCollection[performanceRecord]{
	collection: performanceCollection, name: "Performance samples", shortName: "Performance",
	fields: []adminField[performanceRecord]{
		{Key: "platform", Name: "Platform", Value: func(r performanceRecord) string { return r.Platform }},
		{Key: "renderer", Name: "Renderer", Value: func(r performanceRecord) string { return r.RendererFamily }},
		{Key: "gpu", Name: "GPU vendor", Value: func(r performanceRecord) string { return r.GPUVendor }},
		{Key: "resolution", Name: "Resolution", Value: func(r performanceRecord) string { return r.ResolutionBucket }},
		{Key: "memory", Name: "Memory (GiB)", Value: func(r performanceRecord) string { return r.MemoryGiBBucket }},
		{Key: "cores", Name: "CPU cores", Value: func(r performanceRecord) string { return r.CPUCoresBucket }},
	},
	measure: adminMeasure[performanceRecord]{
		Name: "Median frame", Label: "Median",
		value: func(r performanceRecord) (float64, bool) { return r.FrameMsAvg, true },
		sumUp: func(times []float64) string { return strconv.FormatFloat(median(times), 'f', 1, 64) + " ms" },
	},
	list: adminPerformanceTemplate,
}

var adminNetplay = adminCollection[netplayRecord]{
	collection: netplayCollection, name: "Netplay reports", shortName: "Netplay",
	fields: []adminField[netplayRecord]{
		{Key: "event", Name: "Event", Value: func(r netplayRecord) string { return r.Event }},
	},
	list: adminNetplayTemplate,
}

func (m adminMeasure[T]) of(record T) (float64, bool) {
	if m.value == nil {
		return 0, false
	}
	return m.value(record)
}

func (m adminMeasure[T]) describe(numbers []float64) string {
	if len(numbers) == 0 {
		return "–"
	}
	return m.sumUp(numbers)
}

func median(values []float64) float64 {
	slices.Sort(values)
	middle := len(values) / 2
	if len(values)%2 == 1 {
		return values[middle]
	}
	return (values[middle-1] + values[middle]) / 2
}

func registerAdminCollection[T any, P recordPointer[T]](admin *adminServer, c adminCollection[T]) {
	section := adminSection{collection: c.collection, Path: "/admin/" + string(c.collection), Name: c.name, ShortName: c.shortName}
	admin.sections = append(admin.sections, section)
	admin.addToNavigation("Reports", section)
	header := func(record T) *recordHeader { return P(&record).header() }
	fields := append(slices.Clone(c.fields), adminField[T]{
		Key: "version", Name: "Version", Value: func(record T) string { return header(record).AppVersion },
	})
	text := func(record T) []string {
		var extra []string
		if c.text != nil {
			extra = c.text(record)
		}
		all := make([]string, 0, 1+len(fields)+len(extra))
		all = append(all, header(record).ID)
		for _, field := range fields {
			all = append(all, field.Value(record))
		}
		all = append(all, extra...)
		return all
	}

	// Newest first. Without storage there are none.
	read := func(w http.ResponseWriter, page adminPageData) ([]T, bool) {
		if admin.store == nil {
			return nil, true
		}
		records, err := readRecords[T, P](admin.store, c.collection)
		if err != nil {
			slog.Error("Stored reports could not be read", "error", err)
			page.fail(w, http.StatusServiceUnavailable, "Report storage unavailable")
			return nil, false
		}
		slices.Reverse(records)
		return records, true
	}

	admin.mux.HandleFunc("GET "+section.Path, func(w http.ResponseWriter, r *http.Request) {
		page := admin.pageData(r, section)
		view := page.Query.choose("view", "View", c.defaultView(), adminOption{"summary", "Summary"}, adminOption{"list", "List"})
		page.Query.readFilter()
		if view.Value == "list" {
			page.Query.page()
		}
		if page.refused(w) {
			return
		}
		records, ok := read(w, page)
		if !ok {
			return
		}
		if view.Value == "list" {
			if rows, ok := listPage(w, r, page, records, text, fields...); ok {
				writeHTML(w, c.list, struct {
					adminPageData
					View adminChoice
					List adminRows[T]
				}{page, view, rows})
			}
			return
		}
		records = filterRows(records, page.Query.Filter, text, fields)
		times := make([]time.Time, len(records))
		for i, record := range records {
			times[i] = header(record).ServerTime
		}
		writeHTML(w, adminSummaryTemplate, struct {
			adminPageData
			View adminChoice
			adminSummary
		}{page, view, summarize(page, records, times, fields, c.measure)})
	})
	if c.detail == nil {
		return
	}
	admin.mux.HandleFunc("GET "+section.Path+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		page := admin.pageData(r, section)
		page.Back = c.listPath(section, 1)
		records, ok := read(w, page)
		if !ok {
			return
		}
		path := func(i int) string {
			if i < 0 || i >= len(records) {
				return ""
			}
			return section.Path + "/" + header(records[i]).ID
		}
		i := slices.IndexFunc(records, func(record T) bool { return header(record).ID == r.PathValue("id") })
		if i < 0 {
			page.fail(w, http.StatusNotFound, "Report not found")
			return
		}
		page.Back = c.listPath(section, i/maxAdminRows+1)
		writeHTML(w, c.detail, struct {
			adminPageData
			Record       T
			Newer, Older string
		}{page, records[i], path(i - 1), path(i + 1)})
	})
}

func (c adminCollection[T]) defaultView() string {
	if c.opensAsList {
		return "list"
	}
	return "summary"
}

func (c adminCollection[T]) listPath(section adminSection, page int) string {
	values := url.Values{}
	if !c.opensAsList {
		values.Set("view", "list")
	}
	if page > 1 {
		values.Set("page", strconv.Itoa(page))
	}
	return (&adminQuery{Path: section.Path}).link(values)
}

// adminSummary is what the reports of a collection have in common.
type adminSummary struct {
	Total, Day, Week int
	Measure          string // Names a number about the reports, if they have one.
	Measured         string
	Chart            adminChart
	Breakdowns       []adminBreakdown
}

type adminBreakdown struct {
	Name      string
	Wide      bool
	Measure   string
	Top, Rest []adminShare
	Hidden    int // Values beyond the most common ones.
}

type adminShare struct {
	Value    string
	Link     string // Narrows the summary down to this value.
	Count    int
	Width    float64 // In percent of the highest count.
	Measured string
}

func summarize[T any](page adminPageData, records []T, times []time.Time, fields []adminField[T], measure adminMeasure[T]) adminSummary {
	summary := adminSummary{Total: len(records), Measure: measure.Name}
	for _, at := range times {
		if page.Now.Sub(at) < 24*time.Hour {
			summary.Day++
		}
		if page.Now.Sub(at) < 7*24*time.Hour {
			summary.Week++
		}
	}
	summary.Chart = reportChart(page.Now, collectionRetention(page.Section.collection), times)

	var selected []string
	for _, term := range parseFilter(page.Query.Filter, fields) {
		selected = append(selected, term.field)
	}
	var numbers []float64
	if measure.value != nil {
		numbers = make([]float64, 0, len(records))
		for _, record := range records {
			if number, ok := measure.of(record); ok {
				numbers = append(numbers, number)
			}
		}
	}
	summary.Measured = measure.describe(numbers)
	for _, field := range fields {
		breakdown := adminBreakdown{Name: field.Name, Wide: field.wide}
		measureField := !field.unmeasured && measure.value != nil
		if !field.unmeasured {
			breakdown.Measure = measure.Label
		}
		counts := make(map[string]int)
		var fieldNumbers map[string][]float64
		if measureField {
			fieldNumbers = make(map[string][]float64)
		}
		for _, record := range records {
			value := fieldValue(field, record)
			counts[value]++
			if measureField {
				if number, ok := measure.of(record); ok {
					fieldNumbers[value] = append(fieldNumbers[value], number)
				}
			}
		}
		shares := make([]adminShare, 0, len(counts))
		for value, count := range counts {
			shares = append(shares, adminShare{Value: value, Count: count})
		}
		slices.SortFunc(shares, func(a, b adminShare) int {
			return cmp.Or(cmp.Compare(b.Count, a.Count), strings.Compare(a.Value, b.Value))
		})
		if len(shares) > maxAdminRows {
			shares, breakdown.Hidden = shares[:maxAdminRows], len(shares)-maxAdminRows
		}
		fieldSelected := slices.Contains(selected, field.Key)
		for i := range shares {
			share := &shares[i]
			share.Width = 100 * float64(share.Count) / float64(shares[0].Count)
			if breakdown.Measure != "" {
				share.Measured = measure.describe(fieldNumbers[share.Value])
			}
			if !fieldSelected {
				share.Link = page.Query.withTerm(field.Key, share.Value)
			}
		}
		visible := min(adminBreakdownRows, len(shares))
		breakdown.Top, breakdown.Rest = shares[:visible], shares[visible:]
		summary.Breakdowns = append(summary.Breakdowns, breakdown)
	}
	return summary
}

// reportChart counts reports by the day over the time that they are kept, or by
// the week if that is a year.
func reportChart(now time.Time, retention time.Duration, times []time.Time) adminChart {
	const day = 24 * time.Hour
	title, period := "Reports per day", day
	if retention > 100*day {
		title, period = "Reports per week", 7*day
	}
	// The oldest reports are from a day that has only partly expired.
	columns := make([]chartColumn, (retention+day+period-1)/period)
	end := now.UTC().Truncate(day).Add(day)
	for i := range columns {
		start := end.Add(-time.Duration(len(columns)-i) * period)
		columns[i] = chartColumn{Label: start.Format("Jan 2"), Values: []int64{0}}
	}
	for _, at := range times {
		// A clock that was ahead can leave a report in the future.
		age := max(0, int(end.Add(-1).Sub(at)/period))
		columns[max(0, len(columns)-1-age)].Values[0]++
	}
	return newAdminChart(title, []chartSeries{{"requests", "Reports"}}, columns)
}

// fieldValue is the value that the summary shows and a filter compares.
func fieldValue[T any](field adminField[T], record T) string {
	if value := field.Value(record); value != "" {
		return value
	}
	return "(none)"
}

// filterTerm is one of the things that a filter asks for: text anywhere in an
// entry, or the exact value of a field.
type filterTerm struct {
	field, text string
}

// parseFilter splits a filter at its spaces, except for those within quotes.
func parseFilter[T any](filter string, fields []adminField[T]) []filterTerm {
	filter = strings.ToLower(filter)
	var words []string
	quoted, start := false, 0
	for i, r := range filter {
		if r == '"' {
			quoted = !quoted
		}
		if !quoted && unicode.IsSpace(r) {
			words = append(words, filter[start:i])
			start = i + utf8.RuneLen(r)
		}
	}
	words = append(words, filter[start:])
	var terms []filterTerm
	for _, word := range words {
		term := filterTerm{text: strings.ReplaceAll(word, `"`, "")}
		if key, value, ok := strings.Cut(term.text, ":"); ok && slices.ContainsFunc(fields, func(field adminField[T]) bool { return field.Key == key }) {
			term = filterTerm{key, value}
		}
		if term.text != "" {
			terms = append(terms, term)
		}
	}
	return terms
}

func isASCIIString(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// containsLowerASCII reports whether s contains lowerNeedle (already lowercased
// ASCII) ignoring ASCII case, falling back to full lowercasing if s has non-ASCII
// bytes so Unicode case-folding semantics stay exact.
func containsLowerASCII(s, lowerNeedle string) bool {
	if len(lowerNeedle) == 0 {
		return true
	}
	if !isASCIIString(s) {
		return strings.Contains(strings.ToLower(s), lowerNeedle)
	}
	n := len(lowerNeedle)
	if len(s) < n {
		return false
	}
	first := lowerNeedle[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c != first && c != firstUpper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			b := s[i+j]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func equalLower(s, lowerValue string) bool {
	if isASCIIString(s) && isASCIIString(lowerValue) {
		if len(s) != len(lowerValue) {
			return false
		}
		for i := range len(s) {
			b := s[i]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != lowerValue[i] {
				return false
			}
		}
		return true
	}
	return strings.ToLower(s) == lowerValue
}

// filterRows keeps the rows that have everything a filter asks for. It reuses
// the given slice.
func filterRows[T any](rows []T, filter string, text func(T) []string, fields []adminField[T]) []T {
	terms := parseFilter(filter, fields)
	if len(terms) == 0 {
		return rows
	}
	type resolvedFieldTerm struct {
		fieldIndex int
		value      string
	}
	var fieldTerms []resolvedFieldTerm
	var textTerms []string
	allSimpleText := true
	for _, term := range terms {
		if term.field != "" {
			if idx := slices.IndexFunc(fields, func(field adminField[T]) bool { return field.Key == term.field }); idx >= 0 {
				fieldTerms = append(fieldTerms, resolvedFieldTerm{fieldIndex: idx, value: term.text})
				continue
			}
		}
		if strings.IndexByte(term.text, '\n') >= 0 || !isASCIIString(term.text) {
			allSimpleText = false
		}
		textTerms = append(textTerms, term.text)
	}

	return slices.DeleteFunc(rows, func(row T) bool {
		for _, ft := range fieldTerms {
			if !equalLower(fieldValue(fields[ft.fieldIndex], row), ft.value) {
				return true
			}
		}
		if len(textTerms) == 0 {
			return false
		}
		parts := text(row)
		if allSimpleText {
			for _, term := range textTerms {
				matched := false
				for _, part := range parts {
					if containsLowerASCII(part, term) {
						matched = true
						break
					}
				}
				if !matched {
					return true
				}
			}
			return false
		}
		all := strings.ToLower(strings.Join(parts, "\n"))
		for _, term := range textTerms {
			if !strings.Contains(all, term) {
				return true
			}
		}
		return false
	})
}

// withTerm links to the same page with a field added to the filter. It returns
// nothing if a filter cannot say that.
func (q *adminQuery) withTerm(key, value string) string {
	if strings.Contains(value, `"`) {
		return ""
	}
	if strings.ContainsFunc(value, unicode.IsSpace) {
		value = `"` + value + `"`
	}
	filter := strings.TrimSpace(fmt.Sprintf("%s %s:%s", q.Filter, key, value))
	if utf8.RuneCountInString(filter) > maxAdminFilterLength {
		return ""
	}
	return q.With("q", filter)
}
