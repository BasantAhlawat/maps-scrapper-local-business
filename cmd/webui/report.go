package main

import (
	"encoding/csv"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// numericLeadColumns are written as numbers in Excel so they sort and filter correctly.
var numericLeadColumns = map[string]bool{
	"review_count": true, "review_rating": true, "website_score": true, "technical_score": true,
	"seo_score": true, "content_score": true, "trust_score": true, "conversion_score": true,
	"opportunity_score": true,
}

// jobReport is everything the Summary sheet describes about one run.
type jobReport struct {
	spec    searchSpec
	sp      scrapeParams
	crit    filterCriteria
	stats   marketStats
	kept    int
	skipped []string
	started time.Time
}

// writeLeadsWorkbook writes leads.xlsx with the leads from leadsCSVPath on a
// "Leads" sheet and the search settings and website stats on a "Summary" sheet.
func writeLeadsWorkbook(leadsCSVPath, xlsxPath string, rep jobReport) error {
	leads, err := leadsSheetRows(leadsCSVPath)
	if err != nil {
		return err
	}

	return writeXLSX(xlsxPath, []xlsxSheet{
		{name: "Leads", rows: leads, dataTable: true},
		{name: "Summary", rows: summaryRows(rep)},
	})
}

func leadsSheetRows(path string) ([][]any, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	reader := csv.NewReader(f)
	reader.LazyQuotes = true
	reader.FieldsPerRecord = -1

	records, err := reader.ReadAll()
	if err != nil {
		return nil, err
	}

	if len(records) == 0 {
		return [][]any{{"No businesses matched."}}, nil
	}

	header := records[0]
	rows := make([][]any, 0, len(records))

	headerRow := make([]any, len(header))
	for i, h := range header {
		headerRow[i] = h
	}

	rows = append(rows, headerRow)

	for _, rec := range records[1:] {
		row := make([]any, len(rec))

		for i, v := range rec {
			row[i] = v

			if i < len(header) && numericLeadColumns[header[i]] {
				if n, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
					row[i] = n
				}
			}
		}

		rows = append(rows, row)
	}

	return rows, nil
}

func summaryRows(rep jobReport) [][]any {
	coverage := "Whole city (every map area of each place)"
	if rep.spec.coverage == coverageStandard {
		coverage = "Quick (one search per combination, about 120 results max each)"
	}

	services := make([]string, len(rep.spec.services))
	for i, s := range rep.spec.services {
		services[i] = s.Label
		if len(s.Terms) > 1 || !strings.EqualFold(s.Terms[0], s.Label) {
			services[i] += " (searches: " + strings.Join(s.Terms, ", ") + ")"
		}
	}

	audit := "Off"
	if rep.crit.auditWebsites {
		audit = "On"
	}

	o := rep.stats.Overall

	rows := [][]any{
		{xlsxBold("Search")},
		{"Run started", rep.started.Format("2006-01-02 15:04")},
		{"Types of business", strings.Join(services, "; ")},
		{"Places", strings.Join(rep.spec.places, "; ")},
		{"Coverage", coverage},
		{"Depth / concurrency", fmt.Sprintf("%d / %d", rep.sp.depth, rep.sp.concurrency)},
		{"Filters", describeFilters(rep.crit)},
		{"Website quality check", audit},
		{},
		{xlsxBold("Results")},
		{"Businesses found", o.Total},
		{"Leads (matched your filters)", rep.kept},
	}

	if rep.spec.coverage == coverageThorough {
		rows = append(rows, []any{"Found outside the selected places (not counted)", rep.stats.OutsideArea})
	}

	if len(rep.skipped) > 0 {
		rows = append(rows, []any{"Places not found on the map (skipped)", strings.Join(rep.skipped, "; ")})
	}

	rows = append(rows,
		[]any{},
		[]any{xlsxBold("Website status (all businesses found)"), xlsxBold("Count"), xlsxBold("% of found")},
		[]any{"No website at all", o.NoWebsite, o.NoWebsitePct},
		[]any{"Only a social or free page (Instagram, Linktree, Wix, Yelp...)", o.GenericOnly, o.GenericOnlyPct},
		[]any{"No real website (both of the above)", o.NoRealWebsite, o.NoRealWebsitePct},
		[]any{"Has its own website", o.OwnWebsite, o.OwnWebsitePct},
	)

	if len(rep.stats.Groups) > 1 {
		rows = append(rows,
			[]any{},
			[]any{xlsxBold("By type of business and place"), xlsxBold("Place"), xlsxBold("Found"),
				xlsxBold("No website"), xlsxBold("No website %"), xlsxBold("No real website"), xlsxBold("No real website %")},
		)

		for _, g := range rep.stats.Groups {
			rows = append(rows, []any{g.Service, g.Place, g.Total, g.NoWebsite, g.NoWebsitePct, g.NoRealWebsite, g.NoRealWebsitePct})
		}

		rows = append(rows, []any{"A business found by more than one search is counted once, under the first one."})
	}

	return rows
}

// describeFilters lists the enabled filters grouped as "Must" (AND) and "Any of" (OR).
func describeFilters(crit filterCriteria) string {
	var must, anyOf []string

	for _, op := range crit.ops {
		var d string

		switch op.kind {
		case "no_website":
			d = "No website"
		case "no_phone":
			d = "No phone number"
		case "has_phone":
			d = "Has a phone number"
		case "max_reviews":
			d = fmt.Sprintf("At most %d reviews", op.intVal)
		case "max_rating":
			d = "Rating at most " + strconv.FormatFloat(op.floatVal, 'f', -1, 64)
		case "max_website_score":
			d = fmt.Sprintf("Poor website: score at most %d", op.intVal)
		case "weak_website":
			d = "Weak website (surface scan)"
		case "min_opportunity_score":
			d = fmt.Sprintf("Opportunity score at least %d", op.intVal)
		default:
			d = op.kind
		}

		if op.connector == "or" {
			anyOf = append(anyOf, d)
		} else {
			must = append(must, d)
		}
	}

	var parts []string

	if len(must) > 0 {
		parts = append(parts, "Must: "+strings.Join(must, ", "))
	}

	if len(anyOf) > 0 {
		parts = append(parts, "Any of: "+strings.Join(anyOf, ", "))
	}

	if len(parts) == 0 {
		return "None (every business kept)"
	}

	return strings.Join(parts, "; ")
}
