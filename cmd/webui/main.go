// Command webui provides a minimal local web page for running
// google-maps-scraper with a query list and lead-quality filters, then
// exposes the resulting CSV files as clickable downloads.
package main

import (
	"context"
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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type jobStatus string

const (
	statusScraping  jobStatus = "scraping"
	statusAuditing  jobStatus = "auditing"
	statusFiltering jobStatus = "filtering"
	statusDone      jobStatus = "done"
	statusError     jobStatus = "error"
	statusCancelled jobStatus = "cancelled"
)

type job struct {
	ID            string    `json:"id"`
	Status        jobStatus `json:"status"`
	Error         string    `json:"error,omitempty"`
	RawCount      int       `json:"raw_count"`
	FilteredCount int       `json:"filtered_count"`
	RawCSVURL     string    `json:"raw_csv_url,omitempty"`
	LeadsCSVURL   string    `json:"leads_csv_url,omitempty"`

	cancel context.CancelFunc
}

// filterOp is one enabled filter. Connector decides which group it joins:
// all "and" filters must match, and at least one "or" filter must match.
type filterOp struct {
	kind      string
	connector string // "and" or "or"
	intVal    int
	floatVal  float64
}

type filterCriteria struct {
	ops []filterOp

	// Website quality auditing (fetches and scores each business's website).
	auditWebsites bool
}

// columns holds the CSV column positions the filters need, so lookups stay
// driven by header names rather than fixed offsets.
type columns struct {
	website, phone, reviewCount, reviewRating             int
	hasWebsite, hasPhone, hasReviewCount, hasReviewRating bool
}

var socialDomains = []string{"facebook.com", "instagram.com", "linktr.ee", "twitter.com", "x.com"}

// leadColumns are the scraper columns kept in leads.csv, in output order,
// after the leading Outcome column and before the audit columns.
var leadColumns = []struct{ header, source string }{
	{"Google Map Link", "link"},
	{"title", "title"},
	{"category", "category"},
	{"address", "address"},
	{"website", "website"},
	{"phone", "phone"},
	{"plus_code", "plus_code"},
	{"review_count", "review_count"},
	{"review_rating", "review_rating"},
	{"timezone", "timezone"},
}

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

func handleRun(w http.ResponseWriter, r *http.Request) {
	// The browser submits multipart/form-data (FormData in JS); fall back to
	// ParseForm for plain application/x-www-form-urlencoded submitters (e.g. curl).
	if err := r.ParseMultipartForm(10 << 20); err != nil && err != http.ErrNotMultipart {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	queries := parseQueries(r.FormValue("queries"))
	if len(queries) == 0 {
		http.Error(w, "at least one query is required", http.StatusBadRequest)
		return
	}

	depth := formInt(r, "depth", 1)
	concurrency := formInt(r, "concurrency", 2)
	inactivity := strings.TrimSpace(r.FormValue("inactivity"))

	if inactivity == "" {
		inactivity = "3m"
	}

	crit := filterCriteria{
		auditWebsites: r.FormValue("audit_websites") == "on",
	}

	// Evaluated in this order; each filter's own dropdown joins it to the ones before it.
	for _, kind := range []string{
		"no_website", "no_phone", "has_phone",
		"max_reviews", "max_rating", "max_website_score", "min_opportunity_score",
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

	go runJob(j, queries, depth, concurrency, inactivity, crit)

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

func parseQueries(raw string) []string {
	lines := strings.Split(raw, "\n")
	queries := make([]string, 0, len(lines))

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			queries = append(queries, line)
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

func runJob(j *job, queries []string, depth, concurrency int, inactivity string, crit filterCriteria) {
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

	queriesPath := filepath.Join(jobDir, "queries.txt")
	if err := os.WriteFile(queriesPath, []byte(strings.Join(queries, "\n")+"\n"), 0o644); err != nil {
		failJob(j, fmt.Errorf("cannot write queries file: %w", err))
		return
	}

	rawCSVPath := filepath.Join(jobDir, "results.csv")

	//nolint:gosec // arguments are constructed from validated numeric/duration values, not passed through a shell
	cmd := exec.CommandContext(ctx, scraperBinary,
		"-input", queriesPath,
		"-results", rawCSVPath,
		"-depth", strconv.Itoa(depth),
		"-c", strconv.Itoa(concurrency),
		"-exit-on-inactivity", inactivity,
	)
	// Chrome spawns many child processes; on cancel, kill the whole tree
	// instead of just the top-level scraper process, and don't let a wedged
	// process block Wait() forever.
	cmd.Cancel = func() error { return killProcessTree(cmd) }
	cmd.WaitDelay = 5 * time.Second

	logPath := filepath.Join(jobDir, "scraper.log")

	logFile, err := os.Create(logPath)
	if err != nil {
		failJob(j, fmt.Errorf("cannot create log file: %w", err))
		return
	}
	defer logFile.Close()

	cmd.Stdout = logFile
	cmd.Stderr = logFile

	runErr := cmd.Run()

	if ctx.Err() != nil {
		cancelJob(j)
		return
	}

	if runErr != nil {
		failJob(j, fmt.Errorf("scrape failed (see %s): %w", logPath, runErr))
		return
	}

	mu.Lock()
	j.Status = statusFiltering
	if crit.auditWebsites {
		j.Status = statusAuditing
	}
	mu.Unlock()

	leadsCSVPath := filepath.Join(jobDir, "leads.csv")

	rawCount, filteredCount, err := filterCSV(ctx, rawCSVPath, leadsCSVPath, crit)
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
	j.RawCSVURL = "/downloads/" + j.ID + "/results.csv"
	j.LeadsCSVURL = "/downloads/" + j.ID + "/leads.csv"
	mu.Unlock()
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

// writeEmptyCSV creates an empty (header-less) leads file for a raw CSV that
// had zero rows, so a genuinely empty scrape shows as "0 leads" instead of
// failing the job.
func writeEmptyCSV(outPath string) (total, kept int, err error) {
	if err := os.WriteFile(outPath, nil, 0o644); err != nil {
		return 0, 0, err
	}

	return 0, 0, nil
}

// filterCSV reads a google-maps-scraper CSV, optionally audits each row's
// website for quality, keeps only rows matching crit, and writes them (with
// header, plus audit score columns when auditing is enabled) to outPath. It
// returns the total row count and the count that matched the filter.
func filterCSV(ctx context.Context, inPath, outPath string, crit filterCriteria) (total, kept int, err error) {
	in, err := os.Open(inPath)
	if err != nil {
		return 0, 0, err
	}
	defer in.Close()

	reader := csv.NewReader(in)
	reader.LazyQuotes = true

	header, err := reader.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			// The scrape produced zero results (e.g. no matches, or it exited
			// before writing anything), so the raw CSV is empty - not an error,
			// just an empty lead list.
			return writeEmptyCSV(outPath)
		}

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

	for {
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

	out, err := os.Create(outPath)
	if err != nil {
		return 0, 0, err
	}
	defer out.Close()

	writer := csv.NewWriter(out)
	defer writer.Flush()

	outHeader := []string{"Outcome"}
	for _, c := range leadColumns {
		outHeader = append(outHeader, c.header)
	}

	if crit.auditWebsites {
		outHeader = append(outHeader, auditColumnHeaders...)
	}

	if err := writer.Write(outHeader); err != nil {
		return 0, 0, err
	}

	var keptIdx []int

	for i, row := range rows {
		if matchesCriteria(row, crit, cols, audits[i]) {
			keptIdx = append(keptIdx, i)
		}
	}

	sort.SliceStable(keptIdx, func(a, b int) bool {
		return rowSortKey(rows[keptIdx[a]], cols, audits[keptIdx[a]]) < rowSortKey(rows[keptIdx[b]], cols, audits[keptIdx[b]])
	})

	for _, i := range keptIdx {
		outRow := []string{""} // Outcome is left blank for the user to fill in.

		for _, c := range leadColumns {
			v := ""
			if idx, ok := col[c.source]; ok && idx < len(rows[i]) {
				v = rows[i][idx]
			}

			outRow = append(outRow, v)
		}

		if crit.auditWebsites {
			outRow = append(outRow, auditColumnValues(audits[i])...)
		}

		if err := writer.Write(outRow); err != nil {
			return total, len(keptIdx), err
		}
	}

	return total, len(keptIdx), nil
}

// rowSortKey orders rows with no website first, then by ascending website
// score, then rows that have a website but no score.
func rowSortKey(row []string, cols columns, audit *websiteAudit) int {
	const unscored = 1000

	if !cols.hasWebsite || strings.TrimSpace(row[cols.website]) == "" {
		return -1
	}

	if audit == nil {
		return unscored
	}

	return audit.WebsiteScore
}

// auditRows concurrently audits the website of every row that has one,
// filling in audits[i] (left nil for rows without a usable website).
func auditRows(ctx context.Context, rows [][]string, audits []*websiteAudit, cols columns) {
	const workers = 6

	sem := make(chan struct{}, workers)

	var wg sync.WaitGroup

	for i, row := range rows {
		website := strings.TrimSpace(row[cols.website])
		if website == "" {
			continue
		}

		reviewCount := 0
		if cols.hasReviewCount {
			reviewCount, _ = strconv.Atoi(strings.TrimSpace(row[cols.reviewCount]))
		}

		reviewRating := 0.0
		if cols.hasReviewRating {
			reviewRating, _ = strconv.ParseFloat(strings.TrimSpace(row[cols.reviewRating]), 64)
		}

		if domain := genericSiteDomain(website); domain != "" {
			a := applyOpportunity(genericSiteAudit(domain), reviewCount, reviewRating)
			audits[i] = &a

			continue
		}

		wg.Add(1)
		sem <- struct{}{}

		go func(i int, website string) {
			defer wg.Done()
			defer func() { <-sem }()

			a := applyOpportunity(auditWebsite(ctx, website), reviewCount, reviewRating)
			audits[i] = &a
		}(i, website)
	}

	wg.Wait()
}

// matchesCriteria groups the enabled filters by their connector: every AND
// filter must match, and at least one OR filter must match. The two groups are
// then combined with AND, so "a=AND b=OR c=AND d=OR" means "a & c & (b | d)".
func matchesCriteria(row []string, crit filterCriteria, cols columns, audit *websiteAudit) bool {
	if len(crit.ops) == 0 {
		return true
	}

	andResult, hasAnd := true, false
	orResult, hasOr := false, false

	for _, op := range crit.ops {
		cond := evalOp(op, row, cols, audit)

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

func evalOp(op filterOp, row []string, cols columns, audit *websiteAudit) bool {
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
	return matchHost(website, socialDomains) != ""
}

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
</style>
</head>
<body>
<h1>Google Maps Scraper</h1>

<form id="scrape-form">
  <fieldset>
    <legend>Queries (one per line, e.g. "restaurant in athens")</legend>
    <textarea name="queries" rows="6" placeholder="restaurant in athens&#10;restaurant in rome&#10;restaurant in paris" required></textarea>
  </fieldset>

  <fieldset>
    <legend>Scrape settings</legend>
    <div class="row">
      <label>Depth <input type="number" name="depth" value="1" min="1"></label>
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
      <select name="max_website_score_op" class="connector" disabled><option value="and">AND</option><option value="or">OR</option></select>
      <label class="filter-toggle"><input type="checkbox" name="max_website_score_enabled" data-op="max_website_score_op" data-enables="max_website_score_input" data-audit-filter> Max website score (poor website)</label>
      <input type="number" name="max_website_score" id="max_website_score_input" min="0" max="100" placeholder="e.g. 60" disabled>
    </div>

    <div class="filter-row">
      <select name="min_opportunity_score_op" class="connector" disabled><option value="and">AND</option><option value="or">OR</option></select>
      <label class="filter-toggle"><input type="checkbox" name="min_opportunity_score_enabled" data-op="min_opportunity_score_op" data-enables="min_opportunity_score_input" data-audit-filter> Min opportunity score</label>
      <input type="number" name="min_opportunity_score" id="min_opportunity_score_input" min="0" max="100" placeholder="e.g. 50" disabled>
    </div>
  </fieldset>

  <fieldset>
    <legend>Website quality audit (slower - fetches and scores each business's website)</legend>
    <div class="checks">
      <label><input type="checkbox" name="audit_websites" id="audit-websites-checkbox"> Audit websites for quality</label>
    </div>
    <p style="font-size:.85rem;color:#555;margin:.6rem 0 0">
      Scores technical quality, SEO, content, trust signals, and conversion (CTAs/booking/phone) from the
      website's HTML - no screenshots or visual analysis yet. Opportunity score combines website weakness with
      review count/rating. Required for the "Max website score" and "Min opportunity score" filters above
      (checked automatically when you enable one of those filters). Generic pages listed as the website
      (Instagram/Facebook, Linktree, free blog/site-builder subdomains, Yelp/DoorDash etc.) score 0. Those two
      filters only apply to rows that list some website - also enable "No website" with an OR connector to catch
      businesses with no website at all too. Results are sorted: no website first, then lowest website score.
    </p>
  </fieldset>

  <button type="submit">Run Scrape</button>
  <button type="button" id="cancel-btn" style="display:none">Cancel</button>
</form>

<div id="status"></div>

<script>
const form = document.getElementById('scrape-form');
const statusEl = document.getElementById('status');
const cancelBtn = document.getElementById('cancel-btn');
const auditCheckbox = document.getElementById('audit-websites-checkbox');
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
      document.getElementById(checkbox.dataset.enables).disabled = !checkbox.checked;
    }
    if (checkbox.checked && checkbox.hasAttribute('data-audit-filter')) {
      auditCheckbox.checked = true;
    }
    refreshConnectors();
  });
});

refreshConnectors();

form.addEventListener('submit', async (e) => {
  e.preventDefault();
  clearInterval(pollTimer);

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

    if (j.status === 'scraping') {
      statusEl.innerHTML = 'Scraping Google Maps... this can take a while depending on the number of queries.';
    } else if (j.status === 'auditing') {
      statusEl.innerHTML = 'Scrape finished, auditing website quality... this fetches every business website and can take a while.';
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
        '<a href="' + j.leads_csv_url + '" download>Download filtered leads.csv</a>' +
        '<a href="' + j.raw_csv_url + '" download>Download raw results.csv</a>';
    }
  }, 2000);
}
</script>
</body>
</html>`
