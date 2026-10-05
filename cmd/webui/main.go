// Command webui provides a minimal local web page for running
// google-maps-scraper with a query list and lead-quality filters, then
// exposes the resulting CSV files as clickable downloads.
package main

import (
	"context"
	_ "embed"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type jobStatus string

const (
	statusScraping  jobStatus = "scraping"
	statusLocating  jobStatus = "locating"
	statusAuditing  jobStatus = "auditing"
	statusFiltering jobStatus = "filtering"
	statusDone      jobStatus = "done"
	statusError     jobStatus = "error"
	statusCancelled jobStatus = "cancelled"
)

type job struct {
	ID            string         `json:"id"`
	Status        jobStatus      `json:"status"`
	Error         string         `json:"error,omitempty"`
	RawCount      int            `json:"raw_count"`
	FilteredCount int            `json:"filtered_count"`
	LeadsXLSXURL  string         `json:"leads_xlsx_url,omitempty"`
	Market        *marketStats   `json:"market,omitempty"`
	Step          string         `json:"step,omitempty"`
	Skipped       []string       `json:"skipped,omitempty"`
	Progress      *progress      `json:"progress,omitempty"`
	Live          *websiteCounts `json:"live,omitempty"`
	Areas         []areaReport   `json:"areas,omitempty"`
	Outside       int            `json:"outside,omitempty"`

	cancel context.CancelFunc
}

// filterOp is one enabled filter. Connector decides which group it joins:
// all "and" filters must match, and at least one "or" filter must match.
type filterOp struct {
	kind      string
	connector string // "and" or "or"
	intVal    int
	floatVal  float64
	surface   map[string]bool // weak_website: which surface results count as weak
}

type filterCriteria struct {
	ops []filterOp

	// Website quality auditing (fetches and scores each business's website).
	auditWebsites bool
	// Quick homepage-only check: generic link, expired domain, old design.
	surfaceScan bool
}

// columns holds the CSV column positions the filters need, so lookups stay
// driven by header names rather than fixed offsets.
type columns struct {
	website, phone, reviewCount, reviewRating             int
	hasWebsite, hasPhone, hasReviewCount, hasReviewRating bool
}

type scrapeParams struct {
	queries     []string
	depth       int
	concurrency int
	inactivity  string
	extraArgs   []string
	maxAreas    int // deep map analysis: most map squares searched per place
}

var socialDomains = []string{"facebook.com", "instagram.com", "linktr.ee", "twitter.com", "x.com"}

var (
	dataDir       string
	scraperBinary string

	mu   sync.Mutex
	jobs = map[string]*job{}
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8090", "address to listen on")
	binary := flag.String("scraper-binary", defaultScraperBinary(), "path to the google-maps-scraper binary")
	dir := flag.String("data-dir", "webui-data", "directory to store scrape/filter output")
	flag.Parse()

	scraperBinary = *binary
	dataDir = *dir

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Fatalf("cannot create data dir %q: %v", dataDir, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", handleIndex)
	mux.HandleFunc("GET /catalog.js", handleCatalog)
	mux.HandleFunc("POST /api/run", handleRun)
	mux.HandleFunc("GET /api/status/{id}", handleStatus)
	mux.HandleFunc("POST /api/cancel/{id}", handleCancel)
	mux.Handle("GET /downloads/", http.StripPrefix("/downloads/", http.FileServer(http.Dir(dataDir))))

	log.Printf("Google Maps Scraper Web UI listening on http://%s", *addr)

	if err := http.ListenAndServe(*addr, mux); err != nil {
		log.Fatal(err)
	}
}

func defaultScraperBinary() string {
	if runtime.GOOS == "windows" {
		return "./google-maps-scraper.exe"
	}

	return "./google-maps-scraper"
}

func handleIndex(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The page is compiled into the binary, so a cached copy survives rebuilds
	// and shows a stale UI until a hard refresh.
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(indexHTML))
}

func handleCatalog(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(catalogJS))
}

func handleRun(w http.ResponseWriter, r *http.Request) {
	spec, sp, err := parseSearchSpec(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	crit := filterCriteria{
		auditWebsites: r.FormValue("audit_websites") == "on",
		surfaceScan:   r.FormValue("surface_scan") == "on",
	}

	// Evaluated in this order; each filter's own dropdown joins it to the ones before it.
	for _, kind := range []string{
		"no_website", "no_phone", "has_phone", "max_reviews", "max_rating",
		"weak_website", "max_website_score", "min_opportunity_score",
	} {
		if r.FormValue(kind+"_enabled") != "on" {
			continue
		}

		op := filterOp{kind: kind, connector: connectorValue(r.FormValue(kind + "_op"))}

		switch kind {
		case "max_rating":
			f, err := strconv.ParseFloat(strings.TrimSpace(r.FormValue(kind)), 64)
			if err != nil {
				continue
			}

			op.floatVal = f
		case "max_reviews", "max_website_score", "min_opportunity_score":
			n, err := strconv.Atoi(strings.TrimSpace(r.FormValue(kind)))
			if err != nil {
				continue
			}

			op.intVal = n
		case "weak_website":
			op.surface = map[string]bool{}
			for _, result := range []string{surfaceGeneric, surfaceExpired, surfaceOutdated} {
				if r.FormValue(kind+"_"+result) == "on" {
					op.surface[result] = true
				}
			}

			if len(op.surface) == 0 {
				op.surface = map[string]bool{surfaceGeneric: true, surfaceExpired: true, surfaceOutdated: true}
			}

			crit.surfaceScan = true
		}

		if kind == "max_website_score" || kind == "min_opportunity_score" {
			crit.auditWebsites = true
		}

		crit.ops = append(crit.ops, op)
	}

	id := fmt.Sprintf("%d", time.Now().UnixNano())

	j := &job{ID: id, Status: statusScraping}

	mu.Lock()
	jobs[id] = j
	mu.Unlock()

	go runJob(j, spec, sp, crit)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"job_id": id})
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	mu.Lock()
	j, ok := jobs[id]
	mu.Unlock()

	if !ok {
		http.Error(w, "job not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(j)
}

func handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	mu.Lock()
	j, ok := jobs[id]
	mu.Unlock()

	if !ok {
		http.Error(w, "job not found", http.StatusNotFound)
		return
	}

	mu.Lock()
	cancel := j.cancel
	finished := j.Status == statusDone || j.Status == statusError || j.Status == statusCancelled
	mu.Unlock()

	if finished {
		http.Error(w, "job already finished", http.StatusConflict)
		return
	}

	if cancel == nil {
		http.Error(w, "job cannot be cancelled yet, try again shortly", http.StatusConflict)
		return
	}

	cancel()

	w.WriteHeader(http.StatusAccepted)
}

func searchQueries(spec searchSpec) []string {
	var queries []string

	for _, place := range spec.places {
		for _, service := range spec.services {
			for _, term := range service.Terms {
				queries = append(queries, term+" in "+place)
			}
		}
	}

	return queries
}

func formInt(r *http.Request, name string, def int) int {
	v := strings.TrimSpace(r.FormValue(name))
	if v == "" {
		return def
	}

	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}

	return n
}

func runJob(j *job, spec searchSpec, sp scrapeParams, crit filterCriteria) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mu.Lock()
	j.cancel = cancel
	mu.Unlock()

	jobDir := filepath.Join(dataDir, j.ID)
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		failJob(j, fmt.Errorf("cannot create job dir: %w", err))
		return
	}

	var (
		rawCSVPath string
		ok         bool
	)

	if spec.coverage == coverageThorough {
		rawCSVPath, ok = runDeepSearch(ctx, j, spec, sp, jobDir)
	} else {
		sp.queries = searchQueries(spec)

		mu.Lock()
		j.Progress = &progress{SearchesTotal: len(sp.queries)}
		mu.Unlock()

		setStep(j, statusScraping, fmt.Sprintf("Running %d searches", len(sp.queries)))
		rawCSVPath, ok = runScrape(ctx, j, sp, jobDir, "all")
	}

	if !ok {
		return
	}

	mu.Lock()
	j.Status = statusFiltering
	if crit.auditWebsites || crit.surfaceScan {
		j.Status = statusAuditing
	}
	mu.Unlock()

	leadsPath := filepath.Join(jobDir, "leads.xlsx")

	rawCount, filteredCount, err := filterLeads(ctx, rawCSVPath, leadsPath, crit)
	if err != nil {
		if ctx.Err() != nil {
			cancelJob(j)
			return
		}

		failJob(j, fmt.Errorf("filtering failed: %w", err))

		return
	}

	mu.Lock()
	j.Status = statusDone
	j.RawCount = rawCount
	j.FilteredCount = filteredCount
	j.LeadsXLSXURL = "/downloads/" + j.ID + "/leads.xlsx"
	mu.Unlock()
}

func runScrape(ctx context.Context, j *job, sp scrapeParams, jobDir, name string) (string, bool) {
	queriesPath := filepath.Join(jobDir, "queries-"+name+".txt")
	if err := os.WriteFile(queriesPath, []byte(strings.Join(sp.queries, "\n")+"\n"), 0o644); err != nil {
		failJob(j, fmt.Errorf("cannot write queries file: %w", err))
		return "", false
	}

	rawCSVPath := rawFilePath(jobDir, name)
	args := append([]string{
		"-input", queriesPath,
		"-results", rawCSVPath,
		"-depth", strconv.Itoa(sp.depth),
		"-c", strconv.Itoa(sp.concurrency),
		"-exit-on-inactivity", sp.inactivity,
	}, sp.extraArgs...)

	cmd := exec.CommandContext(ctx, scraperBinary, args...)
	cmd.Cancel = func() error { return killProcessTree(cmd) }
	cmd.WaitDelay = 5 * time.Second

	logPath := filepath.Join(jobDir, "scraper-"+name+".log")
	logFile, err := os.Create(logPath)
	if err != nil {
		failJob(j, fmt.Errorf("cannot create log file: %w", err))
		return "", false
	}
	defer logFile.Close()

	out := io.MultiWriter(logFile, &progressWriter{j: j})
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			cancelJob(j)
		} else {
			failJob(j, fmt.Errorf("scrape failed (see %s): %w", logPath, err))
		}
		return "", false
	}
	if ctx.Err() != nil {
		cancelJob(j)
		return "", false
	}
	return rawCSVPath, true
}

// killProcessTree terminates cmd's process and all of its descendants.
// Plain Process.Kill() only kills the immediate process; on Windows the
// scraper's Chrome child processes would otherwise be left running.
func killProcessTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}

	if runtime.GOOS == "windows" {
		return exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	}

	return cmd.Process.Kill()
}

func cancelJob(j *job) {
	mu.Lock()
	j.Status = statusCancelled
	mu.Unlock()
}

func failJob(j *job, err error) {
	mu.Lock()
	j.Status = statusError
	j.Error = err.Error()
	mu.Unlock()
}

// filterLeads reads a google-maps-scraper CSV, runs the enabled website checks,
// keeps the rows matching crit and writes them to a formatted Excel file at
// outPath. It returns the total row count and the count that matched.
func filterLeads(ctx context.Context, inPath, outPath string, crit filterCriteria) (total, kept int, err error) {
	in, err := os.Open(inPath)
	if err != nil {
		return 0, 0, err
	}
	defer in.Close()

	reader := csv.NewReader(in)
	reader.LazyQuotes = true

	// An empty file means the searches found nothing.
	header, err := reader.Read()
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, fmt.Errorf("reading csv header: %w", err)
	}

	col := make(map[string]int, len(header))
	for i, name := range header {
		col[name] = i
	}

	cols := columns{}
	cols.website, cols.hasWebsite = col["website"]
	cols.phone, cols.hasPhone = col["phone"]
	cols.reviewCount, cols.hasReviewCount = col["review_count"]
	cols.reviewRating, cols.hasReviewRating = col["review_rating"]

	var rows [][]string

	for header != nil {
		row, err := reader.Read()
		if err != nil {
			break
		}

		rows = append(rows, row)
	}

	total = len(rows)

	audits := make([]*websiteAudit, len(rows))

	if crit.auditWebsites && cols.hasWebsite {
		auditRows(ctx, rows, audits, cols)
	}

	surfaces := make([]*surfaceScan, len(rows))

	if crit.surfaceScan && cols.hasWebsite {
		scanSurfaceRows(ctx, rows, surfaces, cols)
	}

	var leads []leadRecord

	for i, row := range rows {
		if matchesCriteria(row, crit, cols, audits[i], surfaces[i]) {
			leads = append(leads, leadRecord{row: row, audit: audits[i], surface: surfaces[i]})
		}
	}

	sheet := xlsxSheet{name: "Leads", rows: leadSheetRows(header, leads, crit), dataTable: true}
	if err := writeXLSX(outPath, []xlsxSheet{sheet}); err != nil {
		return total, 0, err
	}

	return total, len(leads), nil
}

// auditRows concurrently audits the website of every row that has one,
// filling in audits[i] (left nil for rows without a usable website).
func auditRows(ctx context.Context, rows [][]string, audits []*websiteAudit, cols columns) {
	const workers = 6

	sem := make(chan struct{}, workers)

	var wg sync.WaitGroup

	for i, row := range rows {
		website := strings.TrimSpace(row[cols.website])
		if website == "" || isSocialOnly(website) {
			continue
		}

		wg.Add(1)
		sem <- struct{}{}

		go func(i int, website string, row []string) {
			defer wg.Done()
			defer func() { <-sem }()

			a := auditWebsite(ctx, website)

			reviewCount := 0
			if cols.hasReviewCount {
				reviewCount, _ = strconv.Atoi(strings.TrimSpace(row[cols.reviewCount]))
			}

			reviewRating := 0.0
			if cols.hasReviewRating {
				reviewRating, _ = strconv.ParseFloat(strings.TrimSpace(row[cols.reviewRating]), 64)
			}

			a = applyOpportunity(a, reviewCount, reviewRating)
			audits[i] = &a
		}(i, website, row)
	}

	wg.Wait()
}

// scanSurfaceRows runs the quick surface scan for every row with a website.
func scanSurfaceRows(ctx context.Context, rows [][]string, surfaces []*surfaceScan, cols columns) {
	const workers = 10

	sem := make(chan struct{}, workers)

	var wg sync.WaitGroup

	for i, row := range rows {
		website := strings.TrimSpace(row[cols.website])
		if website == "" {
			continue
		}

		wg.Add(1)
		sem <- struct{}{}

		go func(i int, website string) {
			defer wg.Done()
			defer func() { <-sem }()

			s := scanSurface(ctx, website)
			surfaces[i] = &s
		}(i, website)
	}

	wg.Wait()
}

// matchesCriteria groups the enabled filters by their connector: every AND
// filter must match, and at least one OR filter must match. The two groups are
// then combined with AND, so "a=AND b=OR c=AND d=OR" means "a & c & (b | d)".
func matchesCriteria(row []string, crit filterCriteria, cols columns, audit *websiteAudit, surface *surfaceScan) bool {
	if len(crit.ops) == 0 {
		return true
	}

	andResult, hasAnd := true, false
	orResult, hasOr := false, false

	for _, op := range crit.ops {
		cond := evalOp(op, row, cols, audit, surface)

		if op.connector == "or" {
			hasOr = true
			orResult = orResult || cond

			continue
		}

		hasAnd = true
		andResult = andResult && cond
	}

	switch {
	case hasAnd && hasOr:
		return andResult && orResult
	case hasAnd:
		return andResult
	default:
		return orResult
	}
}

func evalOp(op filterOp, row []string, cols columns, audit *websiteAudit, surface *surfaceScan) bool {
	switch op.kind {
	case "no_website":
		return cols.hasWebsite && strings.TrimSpace(row[cols.website]) == ""
	case "no_phone":
		return cols.hasPhone && strings.TrimSpace(row[cols.phone]) == ""
	case "has_phone":
		return cols.hasPhone && strings.TrimSpace(row[cols.phone]) != ""
	case "max_reviews":
		if !cols.hasReviewCount {
			return false
		}

		count, _ := strconv.Atoi(strings.TrimSpace(row[cols.reviewCount]))

		return count <= op.intVal
	case "max_rating":
		if !cols.hasReviewRating {
			return false
		}

		rating, _ := strconv.ParseFloat(strings.TrimSpace(row[cols.reviewRating]), 64)

		return rating > 0 && rating <= op.floatVal
	case "weak_website":
		return surface != nil && op.surface[surface.Result]
	case "max_website_score":
		return audit != nil && audit.WebsiteScore <= op.intVal
	case "min_opportunity_score":
		return audit != nil && audit.OpportunityScore >= op.intVal
	default:
		return false
	}
}

func connectorValue(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "or") {
		return "or"
	}

	return "and"
}

func isSocialOnly(website string) bool {
	lower := strings.ToLower(website)
	for _, domain := range socialDomains {
		if strings.Contains(lower, domain) {
			return true
		}
	}

	return false
}

//go:embed catalog.js
var catalogJS string

const indexHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Google Maps Scraper</title>
<style>
  body { font-family: system-ui, sans-serif; max-width: 720px; margin: 2rem auto; padding: 0 1rem; color: #1a1a1a; }
  h1 { font-size: 1.4rem; }
  fieldset { margin-bottom: 1rem; border: 1px solid #ccc; border-radius: 6px; }
  legend { font-weight: 600; padding: 0 .4rem; }
  label { display: block; margin: .5rem 0 .2rem; }
  textarea { width: 100%; box-sizing: border-box; font-family: monospace; }
  input[type=number], input[type=text] { width: 8rem; }
  .row { display: flex; gap: 1.5rem; flex-wrap: wrap; align-items: center; }
  .checks label { display: inline-flex; align-items: center; gap: .4rem; margin-right: 1rem; }
  button { padding: .6rem 1.2rem; font-size: 1rem; cursor: pointer; }
  #status { margin-top: 1rem; padding: .8rem; border-radius: 6px; background: #f4f4f4; display: none; }
  #status.visible { display: block; }
  #status a { display: inline-block; margin-top: .5rem; margin-right: 1rem; font-weight: 600; }
  .error { color: #b00020; }
  .filter-row { display: flex; align-items: center; gap: .8rem; padding: .5rem .6rem; margin-bottom: .4rem; background: #f7f7f7; border-radius: 4px; }
  .filter-row label { display: inline-flex; align-items: center; gap: .4rem; margin: 0; }
  .filter-row .filter-toggle { font-weight: 600; min-width: 15rem; }
  .filter-row input[type=number] { width: 6rem; }
  .filter-row input[type=number]:disabled { background: #eee; }
  .filter-row .connector { width: 4.5rem; font-size: .8rem; font-weight: 600; }
  .filter-hint { font-size: .85rem; color: #555; margin: 0 0 .8rem; }
  .sub-checks { display: inline-flex; flex-wrap: wrap; gap: .3rem .8rem; font-size: .85rem; }
  .picker-field { margin-bottom: .8rem; }
  .picker-field > label { font-weight: 600; }
  .picker { position: relative; }
  .picker-box { display: flex; flex-wrap: wrap; gap: .35rem; align-items: center; min-height: 2.4rem; padding: .3rem .4rem; border: 1px solid #aaa; border-radius: 4px; background: #fff; cursor: text; }
  .picker-box input { flex: 1; min-width: 12rem; border: none; outline: none; font-size: 1rem; padding: .25rem; }
  .tag { display: inline-flex; align-items: center; gap: .35rem; background: #eef4fd; border: 1px solid #c8dcf7; border-radius: 999px; padding: .1rem .3rem .1rem .6rem; font-size: .9rem; }
  .tag .sub { color: #555; font-size: .8rem; }
  .tag button { border: none; background: none; cursor: pointer; padding: 0 .2rem; font-size: 1rem; }
  .picker-list { position: absolute; z-index: 10; left: 0; right: 0; top: calc(100% + 4px); max-height: 18rem; overflow-y: auto; margin: 0; padding: .25rem 0; list-style: none; background: #fff; border: 1px solid #ccc; border-radius: 4px; box-shadow: 0 6px 18px rgba(0,0,0,.15); }
  .picker-list li { display: flex; align-items: center; gap: .5rem; padding: .4rem .7rem; cursor: pointer; }
  .picker-list li.active { background: #eef4fd; }
  .picker-list li.selected .opt-name::before { content: '\2713  '; color: #1a7f37; font-weight: 700; }
  .picker-list li.group { cursor: default; font-size: .75rem; font-weight: 700; text-transform: uppercase; color: #555; background: #f6f8fa; }
  .picker-list li.empty { cursor: default; color: #555; }
  .opt-name { flex: 1; }
  .opt-meta { color: #555; font-size: .82rem; text-align: right; }
  .badge { display: inline-block; font-size: .7rem; font-weight: 700; padding: .05rem .4rem; border-radius: 4px; margin-left: .3rem; background: #f0f2f4; }
  .picker-actions button { background: none; border: none; color: #0969da; cursor: pointer; padding: 0; font-size: .82rem; }
  .combo-summary { font-size: .9rem; color: #555; }
</style>
</head>
<body>
<h1>Google Maps Scraper</h1>

<form id="scrape-form">
  <fieldset>
    <legend>What and where</legend>
    <div class="picker-field">
      <label>Types of business</label>
      <div class="picker" data-picker="services" data-name="services_json" data-placeholder="Type to search, e.g. dental"></div>
    </div>
    <div class="picker-field">
      <label>Places</label>
      <div class="picker" data-picker="places" data-name="places_json" data-placeholder="Type a city or state, e.g. Jaipur"></div>
    </div>
    <div class="combo-summary"></div>
  </fieldset>

  <fieldset>
    <legend>Search coverage</legend>
    <div class="checks">
      <label><input type="radio" name="coverage" value="standard" checked> Quick - one search per business type per place (about 120 results max each)</label><br>
      <label><input type="radio" name="coverage" value="thorough"> Deep map analysis - find where businesses are and search every busy area (slow)</label>
    </div>
    <div class="row" id="deep-settings" style="display:none">
      <label>Max areas per place <input type="number" name="max_areas" value="300" min="10" max="3000"></label>
    </div>
    <p class="filter-hint" id="deep-hint" style="display:none">
      Uses the place's real boundary and OpenStreetMap data (shops, offices, clinics, restaurants, towns) to find
      where businesses are. Empty land - forests, lakes, farmland, mountains - and anything outside the boundary is
      skipped. Busy areas are searched as 2 km squares; very dense ones are split into 1 km squares and zoomed in
      further. The busiest areas go first, up to the max per place. Each area takes about 30 s per search term
	(divided by concurrency), so 300 areas x 1 term at concurrency 2 is about 75 minutes.
    </p>
  </fieldset>

  <fieldset>
    <legend>Scrape settings</legend>
    <div class="row">
	<label>Depth <input type="number" name="depth" value="3" min="1"></label>
      <label>Concurrency <input type="number" name="concurrency" value="2" min="1"></label>
      <label>Exit after inactivity <input type="text" name="inactivity" value="3m"></label>
    </div>
  </fieldset>

  <fieldset>
    <legend>Filters (check a filter to enable it)</legend>

    <p class="filter-hint">
      Filters are grouped by their connector: every <strong>AND</strong> filter must match, and at least one
      <strong>OR</strong> filter must match. The two groups are then combined with AND - so marking
      a=AND, b=OR, c=AND, d=OR gives <code>a &amp; c &amp; (b | d)</code>.
    </p>

    <div class="filter-row">
      <select name="no_website_op" class="connector" disabled><option value="and">AND</option><option value="or">OR</option></select>
      <label class="filter-toggle"><input type="checkbox" name="no_website_enabled" data-op="no_website_op"> No website</label>
    </div>

    <div class="filter-row">
      <select name="no_phone_op" class="connector" disabled><option value="and">AND</option><option value="or">OR</option></select>
      <label class="filter-toggle"><input type="checkbox" name="no_phone_enabled" data-op="no_phone_op"> No phone number</label>
    </div>

    <div class="filter-row">
      <select name="has_phone_op" class="connector" disabled><option value="and">AND</option><option value="or">OR</option></select>
      <label class="filter-toggle"><input type="checkbox" name="has_phone_enabled" data-op="has_phone_op"> Has phone number</label>
    </div>

    <div class="filter-row">
      <select name="max_reviews_op" class="connector" disabled><option value="and">AND</option><option value="or">OR</option></select>
      <label class="filter-toggle"><input type="checkbox" name="max_reviews_enabled" data-op="max_reviews_op" data-enables="max_reviews_input"> Max reviews</label>
      <input type="number" name="max_reviews" id="max_reviews_input" min="0" placeholder="e.g. 10" disabled>
    </div>

    <div class="filter-row">
      <select name="max_rating_op" class="connector" disabled><option value="and">AND</option><option value="or">OR</option></select>
      <label class="filter-toggle"><input type="checkbox" name="max_rating_enabled" data-op="max_rating_op" data-enables="max_rating_input"> Max rating</label>
      <input type="number" name="max_rating" id="max_rating_input" min="0" max="5" step="0.1" placeholder="e.g. 3.5" disabled>
    </div>

    <div class="filter-row">
      <select name="weak_website_op" class="connector" disabled><option value="and">AND</option><option value="or">OR</option></select>
      <label class="filter-toggle"><input type="checkbox" name="weak_website_enabled" data-op="weak_website_op" data-enables="weak_website_kinds" data-surface-filter> Weak website (surface scan)</label>
      <span id="weak_website_kinds" class="sub-checks">
        <label><input type="checkbox" name="weak_website_generic" checked disabled> Social/free link</label>
        <label><input type="checkbox" name="weak_website_expired" checked disabled> Expired/broken</label>
        <label><input type="checkbox" name="weak_website_outdated" checked disabled> Old design</label>
      </span>
    </div>

    <div class="filter-row">
      <select name="max_website_score_op" class="connector" disabled><option value="and">AND</option><option value="or">OR</option></select>
      <label class="filter-toggle"><input type="checkbox" name="max_website_score_enabled" data-op="max_website_score_op" data-enables="max_website_score_input" data-audit-filter> Max website score (deep scan)</label>
      <input type="number" name="max_website_score" id="max_website_score_input" min="0" max="100" placeholder="e.g. 60" disabled>
    </div>

    <div class="filter-row">
      <select name="min_opportunity_score_op" class="connector" disabled><option value="and">AND</option><option value="or">OR</option></select>
      <label class="filter-toggle"><input type="checkbox" name="min_opportunity_score_enabled" data-op="min_opportunity_score_op" data-enables="min_opportunity_score_input" data-audit-filter> Min opportunity score (deep scan)</label>
      <input type="number" name="min_opportunity_score" id="min_opportunity_score_input" min="0" max="100" placeholder="e.g. 50" disabled>
    </div>
  </fieldset>

  <fieldset>
    <legend>Website checks</legend>
    <div class="checks">
      <label><input type="checkbox" name="surface_scan" id="surface-scan-checkbox"> Surface website scan (fast)</label>
    </div>
    <p class="filter-hint">
      Loads only the homepage code once. Flags: social/free links instead of a real site (Facebook, Instagram,
      Blogspot, Wix subdomain...), expired/parked/broken domains (domain doesn't exist, Wix "not connected",
      "domain for sale", suspended hosting, invalid SSL), and old/unmanaged design (no mobile layout, &lt;font&gt;/table
      layouts, default fonts, harsh colors, fixed 800px width, Flash, old copyright year, no HTTPS). Adds
      surface_result, design_score and surface_issues columns.
    </p>
    <div class="checks">
      <label><input type="checkbox" name="audit_websites" id="audit-websites-checkbox"> Deep website scan (slow)</label>
    </div>
    <p class="filter-hint">
      Scores technical quality, SEO, content, trust signals and conversion (CTAs/booking/phone), and also checks
      robots.txt and sitemap.xml. Opportunity score combines website weakness with review count/rating. Needed for
      the two "deep scan" filters (ticked automatically when you enable one).
    </p>
  </fieldset>

  <button type="submit">Run Scrape</button>
  <button type="button" id="cancel-btn" style="display:none">Cancel</button>
</form>

<div id="status"></div>

<script src="/catalog.js"></script>
<script>
const form = document.getElementById('scrape-form');
const statusEl = document.getElementById('status');
const cancelBtn = document.getElementById('cancel-btn');
const auditCheckbox = document.getElementById('audit-websites-checkbox');
const surfaceCheckbox = document.getElementById('surface-scan-checkbox');
let pollTimer = null;
let currentJobId = null;

// Every enabled filter needs a visible connector, since the connector decides
// which group (AND or OR) the filter belongs to.
const filterToggles = Array.from(document.querySelectorAll('[data-op]'));

function refreshConnectors() {
  filterToggles.forEach((checkbox) => {
    const connector = document.querySelector('[name="' + checkbox.dataset.op + '"]');
    connector.disabled = !checkbox.checked;
    connector.style.visibility = checkbox.checked ? 'visible' : 'hidden';
  });
}

filterToggles.forEach((checkbox) => {
  checkbox.addEventListener('change', () => {
    if (checkbox.dataset.enables) {
      const target = document.getElementById(checkbox.dataset.enables);
      target.disabled = !checkbox.checked;
      target.querySelectorAll('input').forEach((input) => { input.disabled = !checkbox.checked; });
    }
    if (checkbox.checked && checkbox.hasAttribute('data-audit-filter')) {
      auditCheckbox.checked = true;
    }
    if (checkbox.checked && checkbox.hasAttribute('data-surface-filter')) {
      surfaceCheckbox.checked = true;
    }
    refreshConnectors();
  });
});

refreshConnectors();

function escapeHTML(s) {
  const d = document.createElement('div');
  d.textContent = s == null ? '' : String(s);
  return d.innerHTML;
}

const codeBadge = (code) => '<span class="badge">' + (code === 'XX' ? 'Other' : code) + '</span>';

const pickerSources = {
  services: {
    noun: 'type of business',
    items: SERVICES.map((s) => ({
      key: s.label.toLowerCase(), name: s.label, value: { label: s.label, terms: s.terms },
      search: [s.label, ...s.terms, ...(s.aliases || [])].join(' | ').toLowerCase(),
    })),
    custom: (text) => ({ key: text.toLowerCase(), name: text, value: { label: text, terms: [text] }, custom: true }),
    option: (it) => '<span class="opt-name">' + escapeHTML(it.name) + '</span>' +
      (it.value.terms.length > 1 ? '<span class="opt-meta">searches: ' + escapeHTML(it.value.terms.join(', ')) + '</span>' : ''),
    tag: (it) => escapeHTML(it.name),
  },
  places: {
    noun: 'place',
    items: PLACES.map((p) => ({
      key: p.query.toLowerCase(), name: p.name, value: p.query, place: p,
      search: [p.name, p.region, p.country, p.code, p.typeLabel].join(' | ').toLowerCase(),
    })),
    custom: (text) => ({
      key: text.toLowerCase(), name: text, value: text, custom: true,
      place: { kind: 'custom', name: text, region: '', country: 'Typed by you', code: 'XX', typeLabel: '' },
    }),
    group: (it) => it.place.country,
    option: (it) => {
      const p = it.place;
      return '<span class="opt-name">' + escapeHTML(p.name) +
        (p.kind === 'region' ? '<span class="badge">' + escapeHTML(p.typeLabel) + '</span>' : '') + '</span>' +
        '<span class="opt-meta">' + (p.region ? escapeHTML(p.region) + ', ' : '') + escapeHTML(p.country) + '</span>' +
        codeBadge(p.code);
    },
    tag: (it) => {
      const p = it.place;
      const sub = p.kind === 'region' ? p.typeLabel : p.region;
      return escapeHTML(p.name) + (sub ? ' <span class="sub">' + escapeHTML(sub) + '</span>' : '') + codeBadge(p.code);
    },
  },
};

function matchScore(it, q) {
  const name = it.name.toLowerCase();
  if (name.startsWith(q)) return 0;
  if (name.split(/[\s/,.()-]+/).some((w) => w.startsWith(q))) return 1;
  if (it.search.includes(q)) return 2;
  return -1;
}

function createPicker(root, source, onChange) {
  root.innerHTML =
    '<div class="picker-box"><input type="text" autocomplete="off" role="combobox" aria-expanded="false"></div>' +
    '<ul class="picker-list" role="listbox" hidden></ul>' +
    '<input type="hidden" name="' + root.dataset.name + '" value="[]">' +
    '<div class="picker-actions" hidden><button type="button">Clear all</button></div>';

  const box = root.querySelector('.picker-box');
  const input = box.querySelector('input');
  const list = root.querySelector('.picker-list');
  const hidden = root.querySelector('input[type=hidden]');
  const actions = root.querySelector('.picker-actions');
  const selected = [];
  let shown = [];
  let active = 0;

  const isSelected = (it) => selected.some((s) => s.key === it.key);

  function sync() {
    hidden.value = JSON.stringify(selected.map((s) => s.value));
    box.querySelectorAll('.tag').forEach((t) => t.remove());
    selected.forEach((it) => {
      const tag = document.createElement('span');
      tag.className = 'tag';
      tag.innerHTML = source.tag(it) + '<button type="button" aria-label="Remove">&times;</button>';
      tag.querySelector('button').addEventListener('click', (e) => {
        e.stopPropagation();
        toggle(it);
      });
      box.insertBefore(tag, input);
    });
    actions.hidden = selected.length === 0;
    input.placeholder = selected.length ? 'Add more...' : root.dataset.placeholder;
    onChange();
  }

  function toggle(it) {
    const i = selected.findIndex((s) => s.key === it.key);
    if (i >= 0) selected.splice(i, 1); else selected.push(it);
    sync();
    if (!list.hidden) render();
  }

  function render() {
    const q = input.value.trim().toLowerCase();
    shown = !q ? source.items.slice() : source.items
      .map((it, idx) => ({ it, idx, s: matchScore(it, q) }))
      .filter((x) => x.s >= 0)
      .sort((a, b) => a.s - b.s || a.idx - b.idx)
      .map((x) => x.it);
    if (q && !shown.some((it) => it.name.toLowerCase() === q)) shown.push(source.custom(input.value.trim()));
    active = Math.min(Math.max(active, 0), shown.length - 1);

    let html = '';
    let lastGroup = null;
    shown.forEach((it, i) => {
      if (!q && source.group && source.group(it) !== lastGroup) {
        lastGroup = source.group(it);
        html += '<li class="group">' + escapeHTML(lastGroup) + '</li>';
      }
      const cls = (isSelected(it) ? 'selected ' : '') + (i === active ? 'active' : '');
      const body = it.custom
        ? '<span class="opt-name">Add "' + escapeHTML(it.name) + '" as a new ' + source.noun + '</span>'
        : source.option(it);
      html += '<li role="option" data-i="' + i + '" class="' + cls + '">' + body + '</li>';
    });
    list.innerHTML = html || '<li class="empty">No matches</li>';
    const activeEl = list.querySelector('li.active');
    if (activeEl) activeEl.scrollIntoView({ block: 'nearest' });
  }

  function open() {
    list.hidden = false;
    input.setAttribute('aria-expanded', 'true');
    render();
  }

  function close() {
    list.hidden = true;
    input.setAttribute('aria-expanded', 'false');
  }

  function choose(it) {
    toggle(it);
    input.value = '';
    render();
    active = shown.findIndex((s) => s.key === it.key);
    render();
  }

  box.addEventListener('click', () => input.focus());
  input.addEventListener('focus', open);
  input.addEventListener('blur', close);
  input.addEventListener('input', () => { active = 0; open(); });
  input.addEventListener('keydown', (e) => {
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault();
      if (list.hidden) { open(); return; }
      active += e.key === 'ArrowDown' ? 1 : -1;
      render();
    } else if (e.key === 'Enter') {
      e.preventDefault();
      if (!list.hidden && shown[active]) {
        choose(shown[active]);
        close();
      }
    } else if (e.key === 'Escape') {
      close();
    } else if (e.key === 'Backspace' && input.value === '' && selected.length) {
      toggle(selected[selected.length - 1]);
    }
  });
  // mousedown keeps focus in the input so the list stays open.
  list.addEventListener('mousedown', (e) => {
    e.preventDefault();
    const li = e.target.closest('li[data-i]');
    if (li) choose(shown[Number(li.dataset.i)]);
  });
  actions.querySelector('button').addEventListener('click', () => {
    selected.splice(0, selected.length);
    sync();
  });

  sync();

  return {
    selected: () => selected.slice(),
    commitPending() {
      const text = input.value.trim();
      if (!text) return;
      const exact = source.items.find((it) => it.name.toLowerCase() === text.toLowerCase());
      const it = exact || source.custom(text);
      if (!isSelected(it)) toggle(it);
      input.value = '';
    },
  };
}

const pickers = {};

function updateSummary() {
  if (!pickers.services || !pickers.places) return;
  const services = pickers.services.selected();
  const places = pickers.places.selected();
  const el = form.querySelector('.combo-summary');
  if (!services.length || !places.length) {
    el.textContent = 'Pick at least one type of business and one place.';
    return;
  }
  const searches = places.length * services.reduce((n, s) => n + s.value.terms.length, 0);
  el.textContent = services.length + ' type(s) of business x ' + places.length + ' place(s) = ' +
    searches + ' search' + (searches > 1 ? 'es' : '') + '.';
}

form.querySelectorAll('.picker').forEach((root) => {
  pickers[root.dataset.picker] = createPicker(root, pickerSources[root.dataset.picker], updateSummary);
});
updateSummary();

const depthInput = form.elements.depth;
let depthEdited = false;
depthInput.addEventListener('input', () => { depthEdited = true; });

form.querySelectorAll('input[name=coverage]').forEach((radio) => {
  radio.addEventListener('change', () => {
    const deep = form.elements.coverage.value === 'thorough';
    document.getElementById('deep-settings').style.display = deep ? 'flex' : 'none';
    document.getElementById('deep-hint').style.display = deep ? 'block' : 'none';
		if (!depthEdited) depthInput.value = deep ? '3' : '1';
  });
});

function progressHTML(j) {
  let html = '';
  if (j.step) html += escapeHTML(j.step) + '<br>';
  (j.areas || []).forEach((a) => {
    html += escapeHTML(a.place) + ': ' + a.squares + ' areas to search' +
      (a.fallback ? ' (map data unavailable - even grid inside the boundary)'
        : ' of ' + a.busy_squares + ' busy areas, covering ' + a.coverage_pct + '% of ' + a.mapped + ' mapped businesses') + '<br>';
  });
  if (j.skipped && j.skipped.length) html += 'Not found on the map (skipped): ' + escapeHTML(j.skipped.join('; ')) + '<br>';
  const p = j.progress;
  if (p && p.searches_total) {
    html += 'Searches done: ' + p.searches_done + ' of ' + p.searches_total +
      ' (' + Math.round(p.searches_done * 100 / p.searches_total) + '%), businesses found: ' + p.found +
      ', details read: ' + p.details_done + '<br>';
  }
  return html;
}

form.addEventListener('submit', async (e) => {
  e.preventDefault();
  clearInterval(pollTimer);

  pickers.services.commitPending();
  pickers.places.commitPending();
  if (!pickers.services.selected().length || !pickers.places.selected().length) {
    statusEl.className = 'visible';
    statusEl.innerHTML = '<span class="error">Pick at least one type of business and one place.</span>';
    return;
  }

  statusEl.className = 'visible';
  statusEl.innerHTML = 'Starting scrape...';

  const resp = await fetch('/api/run', { method: 'POST', body: new FormData(form) });
  if (!resp.ok) {
    statusEl.innerHTML = '<span class="error">' + await resp.text() + '</span>';
    return;
  }
  const { job_id } = await resp.json();
  currentJobId = job_id;
  cancelBtn.style.display = 'inline-block';
  poll(job_id);
});

cancelBtn.addEventListener('click', async () => {
  if (!currentJobId) return;
  cancelBtn.disabled = true;
  await fetch('/api/cancel/' + currentJobId, { method: 'POST' });
});

function poll(jobId) {
  pollTimer = setInterval(async () => {
    const resp = await fetch('/api/status/' + jobId);
    const j = await resp.json();

    if (j.status === 'locating') {
      statusEl.innerHTML = progressHTML(j) || 'Analysing the map...';
    } else if (j.status === 'scraping') {
      statusEl.innerHTML = progressHTML(j) || 'Scraping Google Maps...';
    } else if (j.status === 'auditing') {
      statusEl.innerHTML = 'Scrape finished, checking websites... this can take a while.';
    } else if (j.status === 'filtering') {
      statusEl.innerHTML = 'Scrape finished, applying filters...';
    } else if (j.status === 'cancelled') {
      clearInterval(pollTimer);
      cancelBtn.style.display = 'none';
      cancelBtn.disabled = false;
      statusEl.innerHTML = 'Cancelled.';
    } else if (j.status === 'error') {
      clearInterval(pollTimer);
      cancelBtn.style.display = 'none';
      cancelBtn.disabled = false;
      statusEl.innerHTML = '<span class="error">Failed: ' + j.error + '</span>';
    } else if (j.status === 'done') {
      clearInterval(pollTimer);
      cancelBtn.style.display = 'none';
      cancelBtn.disabled = false;
      statusEl.innerHTML =
        'Done. ' + j.filtered_count + ' of ' + j.raw_count + ' places matched your filters.<br>' +
        '<a href="' + j.leads_xlsx_url + '" download>Download leads.xlsx</a>';
    }
  }, 2000);
}
</script>
</body>
</html>`
