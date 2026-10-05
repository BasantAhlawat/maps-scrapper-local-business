package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gosom/google-maps-scraper/grid"
)

const (
	maxServices        = 80
	maxPlaces          = 50
	maxTermsPerService = 5
)

// serviceSpec is one selected type of business. Terms are the Google Maps
// searches run for it, e.g. "Hotel / resort" searches "hotel" and "resort".
type serviceSpec struct {
	Label string   `json:"label"`
	Terms []string `json:"terms"`
}

// searchSpec is "every selected service in every selected place".
type searchSpec struct {
	services []serviceSpec
	places   []string
	coverage string
}

// foundRow is one business in the merged results, with the indexes of the
// service and place whose search found it (-1 when unknown).
type foundRow struct {
	row            []string
	service, place int
}

// searchOutcome is the merged, deduplicated result of all searches in a job.
type searchOutcome struct {
	header  []string
	rows    []foundRow
	outside int
	skipped []string
	csvPath string
	jobDir  string
}

var queryIDRe = regexp.MustCompile(`^s(\d+)p(\d+)`)

// parseSearchSpec reads the selected services/places and the advanced scrape
// settings from a form. Whole-city coverage is the default.
func parseSearchSpec(r *http.Request) (searchSpec, scrapeParams, error) {
	// The browser submits multipart/form-data (FormData in JS); fall back to
	// ParseForm for plain application/x-www-form-urlencoded submitters (e.g. curl).
	if err := r.ParseMultipartForm(10 << 20); err != nil && err != http.ErrNotMultipart {
		return searchSpec{}, scrapeParams{}, errors.New("invalid form")
	}

	if err := r.ParseForm(); err != nil {
		return searchSpec{}, scrapeParams{}, errors.New("invalid form")
	}

	var services []serviceSpec
	if raw := r.FormValue("services_json"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &services); err != nil {
			return searchSpec{}, scrapeParams{}, errors.New("invalid services list")
		}
	}

	for _, s := range r.Form["service"] {
		services = append(services, serviceSpec{Label: s})
	}

	var places []string
	if raw := r.FormValue("places_json"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &places); err != nil {
			return searchSpec{}, scrapeParams{}, errors.New("invalid places list")
		}
	}

	places = append(places, r.Form["city"]...)

	spec := searchSpec{
		services: cleanServices(services),
		places:   cleanPlaces(places),
		coverage: coverageThorough,
	}

	if len(spec.services) == 0 || len(spec.places) == 0 {
		return searchSpec{}, scrapeParams{}, errors.New("please pick at least one type of business and one place")
	}

	if len(spec.services) > maxServices || len(spec.places) > maxPlaces {
		return searchSpec{}, scrapeParams{}, fmt.Errorf("please pick at most %d types of business and %d places", maxServices, maxPlaces)
	}

	if r.FormValue("coverage") == coverageStandard {
		spec.coverage = coverageStandard
	}

	inactivity := strings.TrimSpace(r.FormValue("inactivity"))
	if _, err := time.ParseDuration(inactivity); err != nil {
		inactivity = "3m"
	}

	depthDefault := 1
	if spec.coverage == coverageThorough {
		depthDefault = 3
	}

	sp := scrapeParams{
		depth:       formInt(r, "depth", depthDefault),
		concurrency: formInt(r, "concurrency", 2),
		inactivity:  inactivity,
		maxAreas:    min(formInt(r, "max_areas", defaultMaxAreas), maxMaxAreas),
	}

	return spec, sp, nil
}

// cleanSearchText keeps one query to a single bounded line without the
// scraper's "#!#" id delimiter.
func cleanSearchText(s string) string {
	return cleanAnalyzeText(strings.ReplaceAll(s, "#!#", " "))
}

func cleanServices(in []serviceSpec) []serviceSpec {
	seen := map[string]bool{}
	out := make([]serviceSpec, 0, len(in))

	for _, s := range in {
		label := cleanSearchText(s.Label)
		key := strings.ToLower(label)

		if label == "" || seen[key] {
			continue
		}

		seen[key] = true

		var terms []string

		for _, t := range s.Terms {
			if t = cleanSearchText(t); t != "" && len(terms) < maxTermsPerService {
				terms = append(terms, t)
			}
		}

		if len(terms) == 0 {
			terms = []string{label}
		}

		out = append(out, serviceSpec{Label: label, Terms: terms})
	}

	return out
}

func cleanPlaces(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))

	for _, p := range in {
		p = cleanSearchText(p)
		key := strings.ToLower(p)

		if p == "" || seen[key] {
			continue
		}

		seen[key] = true

		out = append(out, p)
	}

	return out
}

// queryLines returns one scraper query line per search term of every service,
// tagged with an id that encodes the service and place indexes.
func queryLines(spec searchSpec, placeIdx int, withPlace bool) []string {
	var lines []string

	for si, s := range spec.services {
		for ti, term := range s.Terms {
			q := term
			if withPlace {
				q += " in " + spec.places[placeIdx]
			}

			lines = append(lines, fmt.Sprintf("%s #!# s%dp%dt%d", q, si, placeIdx, ti))
		}
	}

	return lines
}

func setStep(j *job, status jobStatus, step string) {
	mu.Lock()
	j.Status = status
	j.Step = step
	mu.Unlock()
}

// runSearches searches every service in every place and merges the results
// into results.csv. ok is false if the job failed or was cancelled (already
// recorded on j).
func runSearches(ctx context.Context, j *job, spec searchSpec, sp scrapeParams) (*searchOutcome, bool) {
	jobDir := filepath.Join(dataDir, j.ID)
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		failJob(j, fmt.Errorf("cannot create job dir: %w", err))
		return nil, false
	}

	areas := make([]*grid.BoundingBox, len(spec.places))

	runs, skipped, ok := planRuns(ctx, j, spec, sp, areas)
	if !ok {
		return nil, false
	}

	total := 0
	for _, r := range runs {
		total += r.searches
	}

	mu.Lock()
	j.Skipped = skipped
	j.Progress = &progress{SearchesTotal: total}
	mu.Unlock()

	var files []string

	liveCtx, stopLive := context.WithCancel(ctx)
	defer stopLive()

	liveFiles := make(chan []string, 1)
	go trackLiveStats(liveCtx, j, areas, liveFiles)

	for _, r := range runs {
		files = append(files, rawFilePath(jobDir, r.name))

		select {
		case liveFiles <- append([]string(nil), files...):
		case <-ctx.Done():
		}

		setStep(j, statusScraping, r.step)

		if _, ok := runScrape(ctx, j, r.sp, jobDir, r.name); !ok {
			return nil, false
		}
	}

	stopLive()

	out, err := mergeResults(files, areas, filepath.Join(jobDir, "results.csv"))
	if err != nil {
		failJob(j, fmt.Errorf("merging results failed: %w", err))
		return nil, false
	}

	out.skipped = skipped
	out.jobDir = jobDir

	return out, true
}

// scrapeRun is one google-maps-scraper invocation within a job.
type scrapeRun struct {
	name     string
	step     string
	sp       scrapeParams
	searches int
}

// planRuns builds the scraper runs for spec. Whole-city coverage locates every
// place first (filling areas), so the total number of searches is known before
// scraping starts; places that can't be found are returned as skipped.
func planRuns(ctx context.Context, j *job, spec searchSpec, sp scrapeParams, areas []*grid.BoundingBox) ([]scrapeRun, []string, bool) {
	if spec.coverage != coverageThorough {
		for pi := range spec.places {
			sp.queries = append(sp.queries, queryLines(spec, pi, true)...)
		}

		run := scrapeRun{name: "all", sp: sp, searches: len(sp.queries)}
		run.step = fmt.Sprintf("Running %d searches", run.searches)

		return []scrapeRun{run}, nil, true
	}

	var (
		runs    []scrapeRun
		skipped []string
	)

	for pi, place := range spec.places {
		setStep(j, statusLocating, fmt.Sprintf("Finding place %d of %d on the map: %s", pi+1, len(spec.places), place))

		// Nominatim's usage policy allows at most one request per second.
		if pi > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}

		bbox, _, err := geocodeCity(ctx, place)
		if ctx.Err() != nil {
			cancelJob(j)
			return nil, nil, false
		}

		if err != nil {
			skipped = append(skipped, place)
			continue
		}

		areas[pi] = &bbox

		cellKm, zoom := gridSettings(bbox)
		cellArg := strconv.FormatFloat(cellKm, 'f', 2, 64)
		cellKm, _ = strconv.ParseFloat(cellArg, 64) // count cells exactly as the scraper will
		cells := len(grid.GenerateCells(bbox, cellKm))

		// Each grid cell is searched at its own coordinates, so queries omit the place.
		psp := sp
		psp.queries = queryLines(spec, pi, false)
		psp.extraArgs = []string{
			"-grid-bbox", fmt.Sprintf("%f,%f,%f,%f", bbox.MinLat, bbox.MinLon, bbox.MaxLat, bbox.MaxLon),
			"-grid-cell", cellArg,
			"-zoom", strconv.Itoa(zoom),
		}

		runs = append(runs, scrapeRun{
			name:     "place" + strconv.Itoa(pi+1),
			step:     place,
			sp:       psp,
			searches: cells * len(psp.queries),
		})
	}

	if len(runs) == 0 {
		failJob(j, fmt.Errorf("none of the places could be found on the map: %s", strings.Join(skipped, "; ")))
		return nil, nil, false
	}

	for i := range runs {
		runs[i].step = fmt.Sprintf("Place %d of %d: %s", i+1, len(runs), runs[i].step)
	}

	return runs, skipped, true
}

// trackLiveStats periodically recounts websites in the results written so far,
// so the UI can show running totals. It stops when ctx is cancelled.
func trackLiveStats(ctx context.Context, j *job, areas []*grid.BoundingBox, filesCh <-chan []string) {
	const interval = 10 * time.Second

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var files []string

	for {
		select {
		case <-ctx.Done():
			return
		case files = <-filesCh:
		case <-ticker.C:
			out := &searchOutcome{}
			seen := map[string]bool{}

			for _, path := range files {
				// The file may not exist yet or end mid-row; what can be read is counted.
				_ = readResultsFile(path, areas, seen, out)
			}

			stats := computeMarket(out, searchSpec{})

			mu.Lock()
			j.Live = &stats.Overall
			mu.Unlock()
		}
	}
}

func rawFilePath(jobDir, name string) string {
	return filepath.Join(jobDir, "raw-"+name+".csv")
}

// progress counts the scraper's finished work, parsed from its log output.
type progress struct {
	SearchesDone  int `json:"searches_done"`
	SearchesTotal int `json:"searches_total"`
	// Found is how many new businesses the searches listed; DetailsDone is how
	// many of their pages have been visited so far.
	Found       int `json:"found"`
	DetailsDone int `json:"details_done"`
}

// progressWriter passes the scraper's JSON log lines through to j.Progress.
type progressWriter struct {
	j   *job
	buf []byte
}

func (w *progressWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)

	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}

		w.handleLine(w.buf[:i])
		w.buf = append(w.buf[:0], w.buf[i+1:]...)
	}

	return len(p), nil
}

func (w *progressWriter) handleLine(line []byte) {
	var entry struct {
		Message string `json:"message"`
		Job     string `json:"job"`
	}

	if json.Unmarshal(line, &entry) != nil {
		return
	}

	mu.Lock()
	defer mu.Unlock()

	p := w.j.Progress
	if p == nil {
		return
	}

	switch {
	case entry.Message == "job finished" && strings.Contains(entry.Job, "/maps/search/"):
		p.SearchesDone = min(p.SearchesDone+1, p.SearchesTotal)
	case entry.Message == "job finished" && strings.Contains(entry.Job, "/maps/place/"):
		p.DetailsDone++
	case strings.HasSuffix(entry.Message, " places found"):
		if n, err := strconv.Atoi(strings.TrimSuffix(entry.Message, " places found")); err == nil {
			p.Found += n
		}
	}
}

// mergeResults combines the scraper CSVs, drops businesses outside their
// place's area and duplicates, and writes the result to outPath.
func mergeResults(files []string, areas []*grid.BoundingBox, outPath string) (*searchOutcome, error) {
	out := &searchOutcome{csvPath: outPath}
	seen := map[string]bool{}

	for _, path := range files {
		if err := readResultsFile(path, areas, seen, out); err != nil {
			return nil, err
		}
	}

	f, err := os.Create(outPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if out.header == nil {
		return out, nil
	}

	w := csv.NewWriter(f)

	if err := w.Write(out.header); err != nil {
		return nil, err
	}

	for _, r := range out.rows {
		if err := w.Write(r.row); err != nil {
			return nil, err
		}
	}

	w.Flush()

	return out, w.Error()
}

func readResultsFile(path string, areas []*grid.BoundingBox, seen map[string]bool, out *searchOutcome) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	reader := csv.NewReader(f)
	reader.LazyQuotes = true

	header, err := reader.Read()
	if errors.Is(err, io.EOF) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("reading csv header: %w", err)
	}

	if out.header == nil {
		out.header = header
	}

	col := func(name string) int {
		for i, h := range header {
			if h == name {
				return i
			}
		}

		return -1
	}

	idCol, placeIDCol, linkCol := col("input_id"), col("place_id"), col("link")
	latCol, lonCol := col("latitude"), col("longitude")

	for {
		row, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			continue
		}

		si, pi := parseQueryID(cell(row, idCol))

		if pi >= 0 && pi < len(areas) && areas[pi] != nil && !inArea(row, latCol, lonCol, *areas[pi]) {
			out.outside++
			continue
		}

		key := cell(row, placeIDCol)
		if key == "" {
			key = cell(row, linkCol)
		}

		if key != "" {
			if seen[key] {
				continue
			}

			seen[key] = true
		}

		out.rows = append(out.rows, foundRow{row: row, service: si, place: pi})
	}
}

func cell(row []string, i int) string {
	if i < 0 || i >= len(row) {
		return ""
	}

	return strings.TrimSpace(row[i])
}

// parseQueryID extracts the service and place indexes from an input_id such
// as "s2p1t0" or, for grid searches, "s2p1t0-<uuid>".
func parseQueryID(id string) (service, place int) {
	m := queryIDRe.FindStringSubmatch(id)
	if m == nil {
		return -1, -1
	}

	service, _ = strconv.Atoi(m[1])
	place, _ = strconv.Atoi(m[2])

	return service, place
}
