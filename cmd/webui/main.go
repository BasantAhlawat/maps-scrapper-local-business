// Command webui provides a minimal local web page with two tools: a lead
// finder (scrape every business of a type in a city, filter and download it)
// and a market check (count how many of them have no website).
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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type jobStatus string

const (
	statusLocating  jobStatus = "locating"
	statusScraping  jobStatus = "scraping"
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
	RawCSVURL     string         `json:"raw_csv_url,omitempty"`
	LeadsCSVURL   string         `json:"leads_csv_url,omitempty"`
	LeadsXLSXURL  string         `json:"leads_xlsx_url,omitempty"`
	Market        *marketStats   `json:"market,omitempty"`
	Step          string         `json:"step,omitempty"`
	Skipped       []string       `json:"skipped,omitempty"`
	Progress      *progress      `json:"progress,omitempty"`
	Live          *websiteCounts `json:"live,omitempty"`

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

	j := newJob()

	go runJob(j, spec, sp, crit)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"job_id": j.ID})
}

func newJob() *job {
	j := &job{ID: fmt.Sprintf("%d", time.Now().UnixNano()), Status: statusScraping}

	mu.Lock()
	jobs[j.ID] = j
	mu.Unlock()

	return j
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

// scrapeParams are the google-maps-scraper inputs for one job.
type scrapeParams struct {
	queries     []string
	depth       int
	concurrency int
	inactivity  string
	extraArgs   []string
}

// startJobContext creates the job's cancellable context and registers its
// cancel func so /api/cancel can stop it.
func startJobContext(j *job) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())

	mu.Lock()
	j.cancel = cancel
	mu.Unlock()

	return ctx, cancel
}

func runJob(j *job, spec searchSpec, sp scrapeParams, crit filterCriteria) {
	ctx, cancel := startJobContext(j)
	defer cancel()

	started := time.Now()

	out, ok := runSearches(ctx, j, spec, sp)
	if !ok {
		return
	}

	stats := computeMarket(out, spec)

	mu.Lock()
	j.Market = &stats
	j.Status = statusFiltering
	if crit.auditWebsites {
		j.Status = statusAuditing
	}
	mu.Unlock()

	leadsCSVPath := filepath.Join(out.jobDir, "leads.csv")

	rawCount, filteredCount, err := filterCSV(ctx, out.csvPath, leadsCSVPath, crit)
	if err != nil {
		if ctx.Err() != nil {
			cancelJob(j)
			return
		}

		failJob(j, fmt.Errorf("filtering failed: %w", err))

		return
	}

	rep := jobReport{spec: spec, sp: sp, crit: crit, stats: stats, kept: filteredCount, skipped: out.skipped, started: started}
	if err := writeLeadsWorkbook(leadsCSVPath, filepath.Join(out.jobDir, "leads.xlsx"), rep); err != nil {
		failJob(j, fmt.Errorf("writing the Excel file failed: %w", err))
		return
	}

	mu.Lock()
	j.Status = statusDone
	j.RawCount = rawCount
	j.FilteredCount = filteredCount
	j.RawCSVURL = "/downloads/" + j.ID + "/results.csv"
	j.LeadsCSVURL = "/downloads/" + j.ID + "/leads.csv"
	j.LeadsXLSXURL = "/downloads/" + j.ID + "/leads.xlsx"
	mu.Unlock()
}

// runScrape runs google-maps-scraper once for j, writing its files into
// jobDir with the given name suffix, and returns the results CSV path. ok is
// false if the job was cancelled or failed (already recorded on j).
func runScrape(ctx context.Context, j *job, sp scrapeParams, jobDir, name string) (rawCSVPath string, ok bool) {
	queriesPath := filepath.Join(jobDir, "queries-"+name+".txt")
	if err := os.WriteFile(queriesPath, []byte(strings.Join(sp.queries, "\n")+"\n"), 0o644); err != nil {
		failJob(j, fmt.Errorf("cannot write queries file: %w", err))
		return "", false
	}

	rawCSVPath = rawFilePath(jobDir, name)

	args := append([]string{
		"-input", queriesPath,
		"-results", rawCSVPath,
		"-depth", strconv.Itoa(sp.depth),
		"-c", strconv.Itoa(sp.concurrency),
		"-exit-on-inactivity", sp.inactivity,
	}, sp.extraArgs...)

	//nolint:gosec // arguments are constructed from validated values, not passed through a shell
	cmd := exec.CommandContext(ctx, scraperBinary, args...)
	// Chrome spawns many child processes; on cancel, kill the whole tree
	// instead of just the top-level scraper process, and don't let a wedged
	// process block Wait() forever.
	cmd.Cancel = func() error { return killProcessTree(cmd) }
	cmd.WaitDelay = 5 * time.Second

	logPath := filepath.Join(jobDir, "scraper-"+name+".log")

	logFile, err := os.Create(logPath)
	if err != nil {
		failJob(j, fmt.Errorf("cannot create log file: %w", err))
		return "", false
	}
	defer logFile.Close()

	// One shared writer for both streams, so progress parsing never runs concurrently.
	out := io.MultiWriter(logFile, &progressWriter{j: j})
	cmd.Stdout = out
	cmd.Stderr = out

	runErr := cmd.Run()

	if ctx.Err() != nil {
		cancelJob(j)
		return "", false
	}

	if runErr != nil {
		failJob(j, fmt.Errorf("scrape failed (see %s): %w", logPath, runErr))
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

//go:embed index.html
var indexHTML string

//go:embed catalog.js
var catalogJS string
