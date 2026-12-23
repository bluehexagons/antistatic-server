package main

import (
	"fmt"
	"html/template"
	"math"
	"strconv"
	"strings"
	"time"
)

var adminTemplateFuncs = template.FuncMap{
	"count":      formatCount,
	"duration":   formatDuration,
	"percent":    formatPercent,
	"stylesheet": func() string { return "/admin/style.css?v=" + adminStyleVersion },
}

// formatCount groups digits so that long numbers can be read.
func formatCount(n any) string {
	digits := fmt.Sprint(n)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return digits
}

// formatPercent never rounds a share to none or all unless it is.
func formatPercent(part, whole int64) string {
	if whole == 0 {
		return "–"
	}
	share := 100 * float64(part) / float64(whole)
	switch {
	case part == 0:
		return "0%"
	case part == whole:
		return "100%"
	case share < 0.1:
		return "<0.1%"
	case share > 99.9:
		return ">99.9%"
	}
	return strconv.FormatFloat(share, 'f', 1, 64) + "%"
}

func formatDuration(d time.Duration) string {
	pair := func(large time.Duration, largeUnit string, small time.Duration, smallUnit string) string {
		text := fmt.Sprintf("%d %s", d/large, largeUnit)
		if rest := d % large / small; rest > 0 {
			text += fmt.Sprintf(" %d %s", rest, smallUnit)
		}
		return text
	}
	switch {
	case d <= 0:
		return "0 s"
	case d < time.Millisecond:
		return "<1 ms"
	case d < time.Second:
		return fmt.Sprintf("%d ms", d/time.Millisecond)
	case d < 10*time.Second:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", math.Floor(d.Seconds()*10)/10), ".0") + " s"
	case d < 2*time.Minute:
		return fmt.Sprintf("%d s", d/time.Second)
	case d < time.Hour:
		return pair(time.Minute, "min", time.Second, "s")
	case d < 48*time.Hour:
		return pair(time.Hour, "h", time.Minute, "min")
	}
	return pair(24*time.Hour, "days", time.Hour, "h")
}

// formatQuantile describes the time that a share of a histogram stayed within.
func formatQuantile(bounds []time.Duration, counts []int64, share float64) string {
	if bound, ok := boundQuantile(bounds, counts, share); ok {
		return "≤ " + formatDuration(bound)
	}
	for _, count := range counts {
		if count > 0 {
			return "> " + formatDuration(bounds[len(bounds)-1])
		}
	}
	return "–"
}

// A chart is drawn as SVG on the server, since the admin pages allow neither
// scripts nor inline styles. Positions are percentages, which lets it fill any
// width without stretching its text.
type adminChart struct {
	Title             string
	Link              string        // Leads to more about the same numbers, if set.
	Series            []chartSeries // Stacked from the bottom.
	Top, Half         string        // Scale labels.
	From, Middle, To  string
	Columns           []chartColumn
	ScaleTop, ScaleAt float64 // Where Top and Half are drawn.
}

// chartSeries names a series. Its class picks the color in style.css.
type chartSeries struct {
	Class, Name string
}

type chartColumn struct {
	Label  string // Names the column when pointed at.
	Values []int64
	X      float64
	Slot   float64
	Bars   []chartBar
}

type chartBar struct {
	Class               string
	X, Y, Width, Height float64
}

const (
	chartHeadroom = 4.0  // Above the highest scale label.
	chartGap      = 0.75 // Between the stacked parts of a column.
	chartSliver   = 1.0  // The least height of a count above zero.
)

func newAdminChart(title string, series []chartSeries, columns []chartColumn) adminChart {
	chart := adminChart{Title: title, Series: series, Columns: columns}
	var highest int64
	for _, column := range columns {
		var total int64
		for _, value := range column.Values {
			total += value
		}
		highest = max(highest, total)
	}
	top := chartScale(highest)
	chart.Top, chart.Half = formatCount(top), formatCount(top/2)
	chart.ScaleTop, chart.ScaleAt = chartHeadroom, (100+chartHeadroom)/2
	slot := 100 / float64(len(columns))
	for i := range columns {
		column := &columns[i]
		column.X, column.Slot = float64(i)*slot, slot
		y := 100.0
		for j, value := range column.Values {
			if value == 0 {
				continue
			}
			if y < 100 {
				y -= chartGap
			}
			height := max(chartSliver, float64(value)/float64(top)*(100-chartHeadroom))
			height = min(height, y)
			y -= height
			column.Bars = append(column.Bars, chartBar{series[j].Class, column.X + slot*0.1, y, slot * 0.8, height})
		}
	}
	if len(columns) > 0 {
		chart.From, chart.Middle, chart.To = columns[0].Label, columns[len(columns)/2].Label, columns[len(columns)-1].Label
	}
	return chart
}

// chartScale is the lowest round, even number that is at least highest.
func chartScale(highest int64) int64 {
	for unit := int64(1); ; unit *= 10 {
		for _, step := range []int64{2, 4, 6, 8, 10} {
			if step*unit >= highest {
				return step * unit
			}
		}
	}
}
