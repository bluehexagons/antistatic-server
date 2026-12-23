package main

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxAdminRows         = 50
	maxAdminFilterLength = 100 // The filter box in listing.gohtml has the same limit.
)

// adminQuery is the query string of an admin page. A page asks it for each
// parameter it knows, and the links it makes to other views of the same page
// keep the choices that are in effect.
type adminQuery struct {
	Path    string
	Filter  string
	given   url.Values
	chosen  url.Values // Leaves out defaults.
	invalid string     // Names a parameter that has an unusable value.
}

func newAdminQuery(r *http.Request) *adminQuery {
	query := &adminQuery{Path: r.URL.Path, chosen: url.Values{}}
	var err error
	if query.given, err = url.ParseQuery(r.URL.RawQuery); err != nil {
		query.invalid = "query string"
	}
	return query
}

// value returns a parameter that may be given once. The boolean is false
// without it.
func (q *adminQuery) value(name string) (string, bool) {
	values, ok := q.given[name]
	if !ok {
		return "", false
	}
	if len(values) != 1 {
		q.invalid = name
	}
	return values[0], true
}

// adminChoice is one of a few views that a page offers as links.
type adminChoice struct {
	Label   string
	Value   string
	Options []adminOption

	name, fallback string
	query          *adminQuery
}

type adminOption struct {
	Value, Name string
}

func (c adminChoice) Link(value string) string {
	if value == c.fallback {
		value = ""
	}
	return c.query.With(c.name, value)
}

func (q *adminQuery) choose(name, label, fallback string, options ...adminOption) adminChoice {
	choice := adminChoice{Label: label, Value: fallback, Options: options, name: name, fallback: fallback, query: q}
	value, given := q.value(name)
	if !given {
		return choice
	}
	if !slices.ContainsFunc(options, func(option adminOption) bool { return option.Value == value }) {
		q.invalid = name
		return choice
	}
	choice.Value = value
	if value != fallback {
		q.chosen.Set(name, value)
	}
	return choice
}

func (q *adminQuery) readFilter() {
	text, _ := q.value("q")
	if utf8.RuneCountInString(text) > maxAdminFilterLength {
		q.invalid = "filter"
	}
	if q.Filter = strings.TrimSpace(text); q.Filter != "" {
		q.chosen.Set("q", q.Filter)
	}
}

func (q *adminQuery) page() int {
	text, given := q.value("page")
	if !given {
		return 1
	}
	page, err := strconv.Atoi(text)
	if err != nil || page < 1 {
		q.invalid = "page number"
		return 1
	}
	q.chosen.Set("page", text)
	return page
}

// refused answers a request that has a parameter without a usable value.
func (page adminPageData) refused(w http.ResponseWriter) bool {
	if page.Query.invalid == "" {
		return false
	}
	page.fail(w, http.StatusBadRequest, "Invalid "+page.Query.invalid)
	return true
}

// With links to the same page with one parameter changed, or removed if value
// is empty. Any other view starts at its first page.
func (q *adminQuery) With(name, value string) string {
	values := url.Values{}
	for key := range q.chosen {
		if key != "page" {
			values.Set(key, q.chosen.Get(key))
		}
	}
	if value != "" {
		values.Set(name, value)
	} else {
		values.Del(name)
	}
	return q.link(values)
}

// Here links to exactly what is shown.
func (q *adminQuery) Here() string {
	return q.link(q.chosen)
}

func (q *adminQuery) link(values url.Values) string {
	if len(values) == 0 {
		return q.Path
	}
	return q.Path + "?" + values.Encode()
}

// Kept is what the filter form has to send along with a new filter.
func (q *adminQuery) Kept() map[string]string {
	kept := make(map[string]string)
	for name := range q.chosen {
		if name != "q" && name != "page" {
			kept[name] = q.chosen.Get(name)
		}
	}
	return kept
}

// filterRows keeps the rows whose text has every word of the filter. It reuses
// the given slice.
func filterRows[T any](rows []T, filter string, text func(T) []string) []T {
	words := strings.Fields(strings.ToLower(filter))
	if len(words) == 0 {
		return rows
	}
	return slices.DeleteFunc(rows, func(row T) bool {
		all := strings.ToLower(strings.Join(text(row), "\n"))
		return slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(all, word) })
	})
}

// adminRows is one page of a list.
type adminRows[T any] struct {
	Rows               []T
	First, Last, Total int
	Page, Pages        int
	query              *adminQuery
}

func (r adminRows[T]) PageLink(page int) string {
	return r.query.With("page", strconv.Itoa(page))
}

func (r adminRows[T]) Previous() int { return r.Page - 1 }
func (r adminRows[T]) Next() int     { return r.Page + 1 }

// listPage filters a list and cuts out the requested page. It answers the
// request itself and returns false if there is nothing to show. A list shrinks
// when records expire or the server restarts, so a page that no longer exists
// leads to the last one.
func listPage[T any](w http.ResponseWriter, r *http.Request, data adminPageData, rows []T, text func(T) []string) (adminRows[T], bool) {
	query := data.Query
	query.readFilter()
	page := query.page()
	if data.refused(w) {
		return adminRows[T]{}, false
	}
	rows = filterRows(rows, query.Filter, text)
	list := adminRows[T]{Total: len(rows), Page: page, Pages: max(1, (len(rows)+maxAdminRows-1)/maxAdminRows), query: query}
	if page > list.Pages {
		http.Redirect(w, r, list.PageLink(list.Pages), http.StatusSeeOther)
		return adminRows[T]{}, false
	}
	list.First = (page-1)*maxAdminRows + 1
	list.Last = min(list.Total, page*maxAdminRows)
	list.Rows = rows[list.First-1 : list.Last]
	return list, true
}

// PageStatus says how much of a list is shown.
func (r adminRows[T]) PageStatus() string {
	status := fmt.Sprintf("%s–%s of %s", formatCount(r.First), formatCount(r.Last), formatCount(r.Total))
	if r.Pages == 1 {
		status = formatCount(r.Total)
		if r.Total == 1 {
			status += " entry"
		} else {
			status += " entries"
		}
	}
	if r.query.Filter != "" {
		status += " matching"
	}
	return status
}
