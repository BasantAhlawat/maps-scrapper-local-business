package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gosom/google-maps-scraper/grid"
)

const (
	coverageStandard = "standard"
	coverageThorough = "thorough"

	// maxGridCells caps a thorough scan's size; bigger cities get bigger cells instead.
	maxGridCells   = 150
	maxAnalyzeText = 100

	nominatimURL       = "https://nominatim.openstreetmap.org/search"
	nominatimUserAgent = "google-maps-scraper-webui/1.0 (local market research tool)"
)

// websiteCounts is how many businesses have no website, only a generic page, or their own site.
type websiteCounts struct {
	Total            int     `json:"total"`
	NoWebsite        int     `json:"no_website"`
	NoWebsitePct     float64 `json:"no_website_pct"`
	GenericOnly      int     `json:"generic_only"`
	GenericOnlyPct   float64 `json:"generic_only_pct"`
	NoRealWebsite    int     `json:"no_real_website"`
	NoRealWebsitePct float64 `json:"no_real_website_pct"`
	OwnWebsite       int     `json:"own_website"`
	OwnWebsitePct    float64 `json:"own_website_pct"`
}

// marketGroup is the website breakdown for one service in one place.
type marketGroup struct {
	Service string `json:"service"`
	Place   string `json:"place"`
	websiteCounts
}

// marketStats summarises how many of the found businesses lack a website,
// overall and per service and place.
type marketStats struct {
	Coverage string `json:"coverage"`
	// OutsideArea counts places Google returned outside the searched places (not counted).
	OutsideArea int           `json:"outside_area"`
	Overall     websiteCounts `json:"overall"`
	Groups      []marketGroup `json:"groups"`
}

func (c *websiteCounts) add(website string) {
	c.Total++

	switch {
	case website == "":
		c.NoWebsite++
	case genericSiteDomain(website) != "":
		c.GenericOnly++
	default:
		c.OwnWebsite++
	}
}

func (c *websiteCounts) finish() {
	c.NoRealWebsite = c.NoWebsite + c.GenericOnly
	c.NoWebsitePct = percent(c.NoWebsite, c.Total)
	c.GenericOnlyPct = percent(c.GenericOnly, c.Total)
	c.NoRealWebsitePct = percent(c.NoRealWebsite, c.Total)
	c.OwnWebsitePct = percent(c.OwnWebsite, c.Total)
}

// computeMarket counts websites across all found businesses and per
// service x place, attributing each business to the search that found it first.
func computeMarket(out *searchOutcome, spec searchSpec) marketStats {
	stats := marketStats{Coverage: spec.coverage, OutsideArea: out.outside}

	websiteCol := -1

	for i, h := range out.header {
		if h == "website" {
			websiteCol = i
		}
	}

	skipped := map[string]bool{}
	for _, p := range out.skipped {
		skipped[p] = true
	}

	index := map[[2]int]int{}

	for si, s := range spec.services {
		for pi, p := range spec.places {
			if skipped[p] {
				continue
			}

			index[[2]int{si, pi}] = len(stats.Groups)
			stats.Groups = append(stats.Groups, marketGroup{Service: s.Label, Place: p})
		}
	}

	for _, r := range out.rows {
		website := cell(r.row, websiteCol)
		stats.Overall.add(website)

		if gi, ok := index[[2]int{r.service, r.place}]; ok {
			stats.Groups[gi].add(website)
		}
	}

	stats.Overall.finish()

	for i := range stats.Groups {
		stats.Groups[i].finish()
	}

	return stats
}

// cleanAnalyzeText keeps user input to a single, bounded line, since it is
// written as one line of the scraper's query file.
func cleanAnalyzeText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxAnalyzeText {
		s = s[:maxAnalyzeText]
	}

	return s
}

func inArea(row []string, latCol, lonCol int, area grid.BoundingBox) bool {
	if latCol < 0 || lonCol < 0 || latCol >= len(row) || lonCol >= len(row) {
		return true // no coordinates to check against
	}

	lat, errLat := strconv.ParseFloat(strings.TrimSpace(row[latCol]), 64)
	lon, errLon := strconv.ParseFloat(strings.TrimSpace(row[lonCol]), 64)

	if errLat != nil || errLon != nil {
		return true
	}

	return lat >= area.MinLat && lat <= area.MaxLat && lon >= area.MinLon && lon <= area.MaxLon
}

func percent(part, total int) float64 {
	if total == 0 {
		return 0
	}

	return math.Round(float64(part)*1000/float64(total)) / 10
}

// gridSettings picks a cell size that keeps the scan at or below maxGridCells,
// and a zoom level wide enough for Google Maps to show a whole cell.
func gridSettings(bbox grid.BoundingBox) (cellKm float64, zoom int) {
	return gridSettingsFor(bbox, maxGridCells)
}

// gridSettingsFor is gridSettings with a custom cap on the number of cells.
func gridSettingsFor(bbox grid.BoundingBox, maxCells int) (cellKm float64, zoom int) {
	cellKm = 1.0
	if n := grid.EstimateCellCount(bbox, 1.0); n > maxCells {
		cellKm = math.Ceil(math.Sqrt(float64(n)/float64(maxCells))*10) / 10
	}

	// Per-axis rounding can still overshoot the square-root estimate slightly.
	for grid.EstimateCellCount(bbox, cellKm) > maxCells {
		cellKm += 0.1
	}

	switch {
	case cellKm <= 2:
		zoom = 15
	case cellKm <= 4:
		zoom = 14
	default:
		zoom = 13
	}

	return cellKm, zoom
}

// geocodeCity looks up city's bounding box via OpenStreetMap Nominatim.
func geocodeCity(ctx context.Context, city string) (grid.BoundingBox, string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	q := url.Values{"q": {city}, "format": {"jsonv2"}, "limit": {"1"}}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, nominatimURL+"?"+q.Encode(), nil)
	if err != nil {
		return grid.BoundingBox{}, "", err
	}

	req.Header.Set("User-Agent", nominatimUserAgent)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return grid.BoundingBox{}, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return grid.BoundingBox{}, "", fmt.Errorf("geocoding service returned HTTP %d", resp.StatusCode)
	}

	var results []struct {
		DisplayName string   `json:"display_name"`
		BoundingBox []string `json:"boundingbox"` // minLat, maxLat, minLon, maxLon
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&results); err != nil {
		return grid.BoundingBox{}, "", fmt.Errorf("decoding geocoding response: %w", err)
	}

	if len(results) == 0 || len(results[0].BoundingBox) != 4 {
		return grid.BoundingBox{}, "", fmt.Errorf("no matching place found")
	}

	b := results[0].BoundingBox

	bbox, err := grid.ParseBoundingBox(strings.Join([]string{b[0], b[2], b[1], b[3]}, ","))
	if err != nil {
		return grid.BoundingBox{}, "", err
	}

	return bbox, results[0].DisplayName, nil
}
