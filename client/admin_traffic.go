package client

import (
	"fmt"
	"html/template"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/0ceanslim/grain/server/metrics"
)

// TrafficData is the Operations section's traffic panel: headline
// numbers, three charts drawn here as SVG, and their tables (#12).
type TrafficData struct {
	Empty  bool // nothing recorded yet
	Tiles  []TrafficTile
	Hourly template.HTML // events per hour, last 48 hours
	Daily  template.HTML // events per day, last 90 days
	DBSize template.HTML // database size by day
	Hours  []TrafficRow  // table views, newest first
	Days   []TrafficRow
	// Rejected events and refused connections over the last 24 hours, by
	// reason; only reasons that happened.
	Rejected []ReasonCount
	Refused  []ReasonCount
}

// TrafficTile is one headline number.
type TrafficTile struct{ Label, Value string }

// TrafficRow is one row of a chart's table view.
type TrafficRow struct {
	When, Accepted, Rejected, AvgSize, DBSize string
}

// ReasonCount is a reason and how often it happened.
type ReasonCount struct {
	Reason string
	Count  string
}

// buildTraffic reads the metrics history into the panel's data.
func buildTraffic(now time.Time) TrafficData {
	hours := metrics.Hours()
	days := metrics.Days()
	minutes := metrics.Minutes()
	if len(hours) == 0 && len(minutes) == 0 {
		return TrafficData{Empty: true}
	}
	var d TrafficData

	var lastHour metrics.Bucket
	for _, m := range minutes {
		lastHour.Accepted += m.Accepted
		lastHour.Bytes += m.Bytes
		lastHour.Rejected = mergeCounts(lastHour.Rejected, m.Rejected)
	}
	day := metrics.Sum(now.Add(-24 * time.Hour))
	var refusedConns int64
	for _, v := range day.Refused {
		refusedConns += v
	}
	d.Tiles = []TrafficTile{
		{"accepted, last hour", count(lastHour.Accepted)},
		{"accepted, last 24 h", count(day.Accepted)},
		{"rejected, last 24 h", count(day.RejectedTotal())},
		{"avg event size, 24 h", avgSize(day)},
		{"connections refused, 24 h", count(refusedConns)},
		{"peak connections, 24 h", count(day.PeakConns)},
	}
	d.Rejected = reasonCounts(day.Rejected, metrics.Reasons)
	d.Refused = reasonCounts(day.Refused, metrics.RefuseReasons)

	hourly := lastN(hours, 48)
	d.Hourly = stackedBars(barPoints(hourly, func(t time.Time) string { return t.Format("Jan 2 15:00") }),
		func(t time.Time) string { return t.Format("15:00") }, 12)
	daily := lastN(days, 90)
	d.Daily = stackedBars(barPoints(daily, func(t time.Time) string { return t.Format("Mon Jan 2") }),
		func(t time.Time) string { return t.Format("Jan 2") }, 15)
	d.DBSize = sizeLine(days)

	for i := len(hourly) - 1; i >= 0; i-- {
		d.Hours = append(d.Hours, tableRow(hourly[i], "Jan 2 15:00"))
	}
	for i := len(daily) - 1; i >= 0; i-- {
		d.Days = append(d.Days, tableRow(daily[i], "Mon Jan 2"))
	}
	return d
}

func mergeCounts(dst, src map[string]int64) map[string]int64 {
	for k, v := range src {
		if dst == nil {
			dst = map[string]int64{}
		}
		dst[k] += v
	}
	return dst
}

func lastN(bs []metrics.Bucket, n int) []metrics.Bucket {
	if len(bs) > n {
		return bs[len(bs)-n:]
	}
	return bs
}

func reasonCounts(m map[string]int64, order []string) []ReasonCount {
	var out []ReasonCount
	for _, r := range order {
		if v := m[r]; v > 0 {
			out = append(out, ReasonCount{r, count(v)})
		}
	}
	return out
}

func tableRow(b metrics.Bucket, layout string) TrafficRow {
	r := TrafficRow{
		When:     time.Unix(b.Start, 0).UTC().Format(layout),
		Accepted: count(b.Accepted),
		Rejected: count(b.RejectedTotal()),
		AvgSize:  avgSize(b),
	}
	if b.DBBytes > 0 {
		r.DBSize = byteSize(b.DBBytes)
	}
	return r
}

func avgSize(b metrics.Bucket) string {
	if b.Accepted == 0 {
		return "–"
	}
	return byteSize(b.Bytes / b.Accepted)
}

// count formats n with thousands separators.
func count(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		return "-" + s
	}
	return s
}

// byteSize formats n bytes as B, KB, MB or GB.
func byteSize(n int64) string {
	f := float64(n)
	for _, u := range []string{"B", "KB", "MB", "GB"} {
		if f < 1024 || u == "GB" {
			if u == "B" {
				return fmt.Sprintf("%d B", n)
			}
			return strings.TrimSuffix(strconv.FormatFloat(f, 'f', 1, 64), ".0") + " " + u
		}
		f /= 1024
	}
	return ""
}

// compact formats an axis value: 950, 1.2k, 3.4M.
func compact(v float64) string {
	switch {
	case v >= 1e6:
		return strings.TrimSuffix(strconv.FormatFloat(v/1e6, 'f', 1, 64), ".0") + "M"
	case v >= 1e3:
		return strings.TrimSuffix(strconv.FormatFloat(v/1e3, 'f', 1, 64), ".0") + "k"
	}
	return strconv.FormatFloat(v, 'f', 0, 64)
}

// niceCeil rounds v up to 1, 2 or 5 times a power of ten.
func niceCeil(v float64) float64 {
	if v <= 0 {
		return 1
	}
	p := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 5, 10} {
		if m*p >= v {
			return m * p
		}
	}
	return 10 * p
}

// Chart geometry, in viewBox units.
const (
	vbW, vbH        = 720, 200
	plotL, plotR    = 48, 712
	plotT, plotB    = 10, 172
	xLabelY         = 190
	segGap          = 2 // surface gap between stacked segments
	dataEndRadius   = 4
	minHitWidthUnit = 6
)

type barPoint struct {
	t        time.Time
	tip      string
	accepted int64
	rejected int64
}

func barPoints(bs []metrics.Bucket, tipTime func(time.Time) string) []barPoint {
	out := make([]barPoint, 0, len(bs))
	for _, b := range bs {
		t := time.Unix(b.Start, 0).UTC()
		out = append(out, barPoint{t: t, tip: tipTime(t), accepted: b.Accepted, rejected: b.RejectedTotal()})
	}
	return out
}

// stackedBars draws accepted (series 1, at the baseline) and rejected
// (series 2, stacked on top) per bucket, with a y axis, a label every
// labelEvery buckets and a hover title over each column's full height.
func stackedBars(pts []barPoint, xLabel func(time.Time) string, labelEvery int) template.HTML {
	if len(pts) == 0 {
		return ""
	}
	var max int64
	for _, p := range pts {
		if v := p.accepted + p.rejected; v > max {
			max = v
		}
	}
	top := niceCeil(float64(max))
	y := func(v float64) float64 { return plotB - v/top*(plotB-plotT) }

	var b strings.Builder
	fmt.Fprintf(&b, `<svg viewBox="0 0 %d %d" class="viz-chart" role="img" aria-label="Accepted and rejected events">`, vbW, vbH)
	axis(&b, top, y)

	slot := float64(plotR-plotL) / float64(len(pts))
	barW := math.Max(2, math.Min(slot*0.7, 24))
	for i, p := range pts {
		x := plotL + slot*float64(i) + (slot-barW)/2
		base := float64(plotB)
		if p.accepted > 0 {
			h := base - y(float64(p.accepted))
			fmt.Fprintf(&b, `<path class="viz-s1" d="%s"/>`, barPath(x, base-h, barW, h, p.rejected == 0))
			base -= h
		}
		if p.rejected > 0 {
			h := float64(plotB) - y(float64(p.rejected))
			if p.accepted > 0 {
				base -= segGap
			}
			fmt.Fprintf(&b, `<path class="viz-s2" d="%s"/>`, barPath(x, base-h, barW, h, true))
		}
		// Hit target: the whole column, wider than the bar.
		hitW := math.Max(slot, minHitWidthUnit)
		fmt.Fprintf(&b, `<rect class="viz-hit" x="%.1f" y="%d" width="%.1f" height="%d"><title>%s: %s accepted, %s rejected</title></rect>`,
			plotL+slot*float64(i)-(hitW-slot)/2, plotT, hitW, plotB-plotT,
			template.HTMLEscapeString(p.tip), count(p.accepted), count(p.rejected))
		if i%labelEvery == 0 {
			fmt.Fprintf(&b, `<text class="viz-label" x="%.1f" y="%d" text-anchor="middle">%s</text>`,
				plotL+slot*(float64(i)+0.5), xLabelY, template.HTMLEscapeString(xLabel(p.t)))
		}
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// axis draws three recessive gridlines with their values.
func axis(b *strings.Builder, top float64, y func(float64) float64) {
	for _, v := range []float64{0, top / 2, top} {
		fmt.Fprintf(b, `<line class="viz-grid" x1="%d" x2="%d" y1="%.1f" y2="%.1f"/>`, plotL, plotR, y(v), y(v))
		fmt.Fprintf(b, `<text class="viz-label" x="%d" y="%.1f" text-anchor="end" dominant-baseline="middle">%s</text>`,
			plotL-6, y(v), compact(v))
	}
}

// barPath is a bar from (x, yTop) down h units; rounded tells whether its
// top is the data end, which gets rounded corners.
func barPath(x, yTop, w, h float64, rounded bool) string {
	r := 0.0
	if rounded {
		r = math.Min(dataEndRadius, math.Min(w/2, h))
	}
	bottom := yTop + h
	return fmt.Sprintf("M%.1f %.1fV%.1fQ%.1f %.1f %.1f %.1fH%.1fQ%.1f %.1f %.1f %.1fV%.1fZ",
		x, bottom, yTop+r, x, yTop, x+r, yTop, x+w-r, x+w, yTop, x+w, yTop+r, bottom)
}

// sizeLine draws the database size at the end of each day, with the last
// value labelled.
func sizeLine(days []metrics.Bucket) template.HTML {
	var pts []metrics.Bucket
	for _, d := range days {
		if d.DBBytes > 0 {
			pts = append(pts, d)
		}
	}
	if len(pts) < 2 {
		return ""
	}
	var max int64
	for _, p := range pts {
		max = int64(math.Max(float64(max), float64(p.DBBytes)))
	}
	const mb = 1 << 20
	top := niceCeil(float64(max) / mb)
	y := func(v float64) float64 { return plotB - v/top*(plotB-plotT) }
	step := float64(plotR-plotL-60) / float64(len(pts)-1) // room for the end label

	var b strings.Builder
	fmt.Fprintf(&b, `<svg viewBox="0 0 %d %d" class="viz-chart" role="img" aria-label="Database size by day">`, vbW, vbH)
	for _, v := range []float64{0, top / 2, top} {
		fmt.Fprintf(&b, `<line class="viz-grid" x1="%d" x2="%d" y1="%.1f" y2="%.1f"/>`, plotL, plotR, y(v), y(v))
		fmt.Fprintf(&b, `<text class="viz-label" x="%d" y="%.1f" text-anchor="end" dominant-baseline="middle">%s</text>`,
			plotL-6, y(v), byteSize(int64(v*mb)))
	}
	var path strings.Builder
	every := int(math.Max(1, math.Ceil(float64(len(pts))/6)))
	for i, p := range pts {
		x := plotL + step*float64(i)
		py := y(float64(p.DBBytes) / mb)
		if i == 0 {
			fmt.Fprintf(&path, "M%.1f %.1f", x, py)
		} else {
			fmt.Fprintf(&path, "L%.1f %.1f", x, py)
		}
		t := time.Unix(p.Start, 0).UTC()
		fmt.Fprintf(&b, `<rect class="viz-hit" x="%.1f" y="%d" width="%.1f" height="%d"><title>%s: %s</title></rect>`,
			x-math.Max(step, minHitWidthUnit)/2, plotT, math.Max(step, minHitWidthUnit), plotB-plotT,
			t.Format("Mon Jan 2"), byteSize(p.DBBytes))
		if i%every == 0 {
			fmt.Fprintf(&b, `<text class="viz-label" x="%.1f" y="%d" text-anchor="middle">%s</text>`, x, xLabelY, t.Format("Jan 2"))
		}
	}
	fmt.Fprintf(&b, `<path class="viz-line" d="%s"/>`, path.String())
	last := pts[len(pts)-1]
	lx, ly := plotL+step*float64(len(pts)-1), y(float64(last.DBBytes)/mb)
	fmt.Fprintf(&b, `<circle class="viz-dot" cx="%.1f" cy="%.1f" r="4"/>`, lx, ly)
	fmt.Fprintf(&b, `<text class="viz-value" x="%.1f" y="%.1f" dominant-baseline="middle">%s</text>`, lx+8, ly, byteSize(last.DBBytes))
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}
