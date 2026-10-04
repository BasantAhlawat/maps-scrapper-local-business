package main

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
)

// leadRecord is one kept business with its optional website check results.
type leadRecord struct {
	row     []string
	audit   *websiteAudit
	surface *surfaceScan
}

// leadColumn is one column of the Leads sheet, in display order.
type leadColumn struct {
	header string
	value  func(get func(string) string, l leadRecord) any
}

func textCol(header, source string) leadColumn {
	return leadColumn{header, func(get func(string) string, _ leadRecord) any { return get(source) }}
}

func numberCol(header, source string) leadColumn {
	return leadColumn{header, func(get func(string) string, _ leadRecord) any {
		if n, err := strconv.ParseFloat(get(source), 64); err == nil {
			return n
		}

		return ""
	}}
}

func addressCol(header, field string) leadColumn {
	return leadColumn{header, func(get func(string) string, _ leadRecord) any {
		var addr map[string]string
		_ = json.Unmarshal([]byte(get("complete_address")), &addr)

		return addr[field]
	}}
}

var baseLeadColumns = []leadColumn{
	textCol("Business name", "title"),
	textCol("Phone", "phone"),
	{"Google Maps", func(get func(string) string, _ leadRecord) any {
		if link := get("link"); link != "" {
			return xlsxLink{url: link, text: "Open in Maps"}
		}

		return ""
	}},
	{"Website", func(get func(string) string, _ leadRecord) any {
		if site := get("website"); site != "" {
			return xlsxLink{url: normalizeAuditURL(site), text: site}
		}

		return ""
	}},
	textCol("Category", "category"),
	textCol("Address", "address"),
	numberCol("Rating", "review_rating"),
	numberCol("Reviews", "review_count"),
	textCol("Emails", "emails"),
	textCol("Business status", "status"),
	{"Owner", func(get func(string) string, _ leadRecord) any {
		var owner struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal([]byte(get("owner")), &owner)

		return strings.TrimSpace(strings.TrimSuffix(owner.Name, "(Owner)"))
	}},
	textCol("Plus code", "plus_code"),
	addressCol("Street", "street"),
	addressCol("Area", "borough"),
	addressCol("City", "city"),
	addressCol("Postal code", "postal_code"),
	addressCol("State", "state"),
	addressCol("Country", "country"),
	numberCol("Latitude", "latitude"),
	numberCol("Longitude", "longitude"),
	textCol("Timezone", "timezone"),
	textCol("Description", "descriptions"),
}

var surfaceLeadColumns = []leadColumn{
	{"Website check", func(_ func(string) string, l leadRecord) any {
		if l.surface == nil {
			return ""
		}

		return surfaceResultLabels[l.surface.Result]
	}},
	{"Website issues", func(_ func(string) string, l leadRecord) any {
		if l.surface == nil {
			return ""
		}

		return strings.Join(l.surface.Issues, "; ")
	}},
}

var deepLeadColumns = []leadColumn{
	{"Website score", func(_ func(string) string, l leadRecord) any {
		if l.audit == nil {
			return ""
		}

		return l.audit.WebsiteScore
	}},
	{"Opportunity score", func(_ func(string) string, l leadRecord) any {
		if l.audit == nil {
			return ""
		}

		return l.audit.OpportunityScore
	}},
	{"Deep scan notes", func(_ func(string) string, l leadRecord) any {
		if l.audit == nil {
			return ""
		}

		return auditColumnValues(l.audit)[len(auditColumnHeaders)-1]
	}},
}

// trackingHeaders are left empty for the user's own follow-up.
var trackingHeaders = []string{"Lead status", "Notes"}

// leadSheetRows builds the Leads sheet: important columns first, weakest web
// presence first.
func leadSheetRows(header []string, leads []leadRecord, crit filterCriteria) [][]any {
	cols := append([]leadColumn{}, baseLeadColumns...)
	if crit.surfaceScan {
		cols = append(cols, surfaceLeadColumns...)
	}

	if crit.auditWebsites {
		cols = append(cols, deepLeadColumns...)
	}

	idx := make(map[string]int, len(header))
	for i, h := range header {
		idx[h] = i
	}

	sort.SliceStable(leads, func(a, b int) bool {
		ka, sa := leadSortKey(leads[a], idx)
		kb, sb := leadSortKey(leads[b], idx)

		if ka != kb {
			return ka < kb
		}

		return sa < sb
	})

	headerRow := make([]any, 0, len(cols)+len(trackingHeaders))
	for _, c := range cols {
		headerRow = append(headerRow, c.header)
	}

	for _, h := range trackingHeaders {
		headerRow = append(headerRow, h)
	}

	rows := [][]any{headerRow}

	for _, l := range leads {
		get := func(name string) string {
			if i, ok := idx[name]; ok && i < len(l.row) {
				return strings.TrimSpace(l.row[i])
			}

			return ""
		}

		row := make([]any, 0, len(headerRow))
		for _, c := range cols {
			row = append(row, c.value(get, l))
		}

		rows = append(rows, row)
	}

	return rows
}

// leadSortKey ranks web presence: no website, expired/broken, generic link,
// old design, then everything else; ties go to the lower deep-scan score.
func leadSortKey(l leadRecord, idx map[string]int) (rank, score int) {
	score = 1000
	if l.audit != nil {
		score = l.audit.WebsiteScore
	}

	website := ""
	if i, ok := idx["website"]; ok && i < len(l.row) {
		website = strings.TrimSpace(l.row[i])
	}

	switch {
	case website == "":
		return 0, score
	case l.surface != nil && l.surface.Result == surfaceExpired:
		return 1, score
	case genericSiteDomain(website) != "" || (l.surface != nil && l.surface.Result == surfaceGeneric):
		return 2, score
	case l.surface != nil && l.surface.Result == surfaceOutdated:
		return 3, score
	default:
		return 4, score
	}
}
