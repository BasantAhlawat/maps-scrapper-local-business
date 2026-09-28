# Local Setup & Usage (Windows, Lead-Finder Edition)

This is a customised fork of [gosom/google-maps-scraper](https://github.com/gosom/google-maps-scraper) that runs natively on Windows (no Docker) and adds a local **Web UI** for finding sales leads. The Web UI has lead filters, website quality scoring and sorted CSV output.

For the upstream scraper's full feature set (REST API, SaaS mode, proxies, grid search, and more), see [README.md](README.md).

---

## 1. Prerequisites

| Requirement | Notes |
|---|---|
| Windows 10/11 | Tested with PowerShell 5.1 |
| Git | `winget install Git.Git` or https://git-scm.com/download/win |
| Go **1.27.1+** | `winget install GoLang.Go` or https://go.dev/dl/. Default path: `C:\Program Files\Go` |
| Internet access | Needed to scrape Google Maps and to fetch business websites for the audit |

Docker is **not** required. Close and reopen PowerShell after installing Git and Go so they're on `PATH`.

---

## 2. One-time setup (fresh laptop)

```powershell
# Clone the project into a folder of your choice
cd $HOME\Documents
git clone https://github.com/BasantAhlawat/maps-scrapper-local-business.git
cd maps-scrapper-local-business

# Only needed if "go version" isn't recognized (repeat in every new terminal)
$env:Path += ";C:\Program Files\Go\bin"
go version   # should print go1.27.1 or newer

# Download dependencies
go mod download

# Install the Chromium browser used by Playwright (one-time, ~150 MB)
go run github.com/mxschmitt/playwright-go/cmd/playwright@v0.6100.0 install chromium

# Build the scraper and the Web UI
go build -o google-maps-scraper.exe .
go build -o webui.exe ./cmd/webui
```

After this, both `google-maps-scraper.exe` and `webui.exe` are in the project folder. The `.exe` files, scrape results and `webui-data\` are not stored in git, so every new laptop builds its own.

> **Rebuild after pulling or editing code** (`git pull`, then the two `go build` commands). Stop `webui.exe` first (Ctrl+C), because Windows won't overwrite a running `.exe`.

> **Corporate network?** If `go mod download` or the Chromium install fails with TLS/certificate errors, your network is probably intercepting HTTPS. Run it on a home network or ask IT for the proxy settings (`$env:HTTPS_PROXY`).

---

## 3. Run the Web UI (recommended)

```powershell
$env:Path += ";C:\Program Files\Go\bin"
.\webui.exe
```

Then open **http://127.0.0.1:8090** in your browser.

### Web UI options

| Flag | Default | Description |
|---|---|---|
| `-addr` | `127.0.0.1:8090` | Address and port to listen on |
| `-scraper-binary` | `./google-maps-scraper.exe` | Path to the scraper binary |
| `-data-dir` | `webui-data` | Where each job's output is stored |

Example: `.\webui.exe -addr 127.0.0.1:9000`

### Using the form

1. **Queries**: one search per line, e.g.
   ```
   restaurants in south carolina
   dentist in austin tx
   ```
   Each line runs as a separate search. List several cities to cover several cities.
2. **Scrape settings**
   - **Depth**: how far to scroll each result list. Higher values find more places and take longer (1 is a quick test, 10-20 is thorough).
   - **Concurrency**: number of parallel browser workers (2-8 is typical).
   - **Exit after inactivity**: stop the scrape once no job has finished for this long (e.g. `3m`).
3. **Filters**: tick a filter's checkbox to enable it, then choose its **AND/OR** connector:

   | Filter | Keeps rows where... |
   |---|---|
   | No website | the website field is blank |
   | No phone number | the phone field is blank |
   | Has phone number | a phone number is present |
   | Max reviews *N* | review count <= N |
   | Max rating *N* | rating <= N (unrated places excluded) |
   | Max website score *N* | website quality score <= N (needs the audit) |
   | Min opportunity score *N* | opportunity score >= N (needs the audit) |

   **How connectors combine:** every **AND** filter must match, and **at least one** **OR** filter must match. For example, a=AND, b=OR, c=AND, d=OR means `a & c & (b | d)`.

   > **Common mistake:** "No website" = AND together with "Max website score" = AND always gives **0 results**, because a business can't have no website and also have a website score. To get "no website **or** a poor website, with a phone number", use:
   > - Has phone number: **AND**
   > - No website: **OR**
   > - Max website score (e.g. 50): **OR**

4. **Website quality audit** (optional and slower): fetches each business's website and scores it. This option is ticked automatically when you enable either score filter.
5. Click **Run Scrape**. The status goes through `scraping` -> `auditing`/`filtering` -> `done`. Use **Cancel** to stop a running job (this also kills its Chrome processes).
6. When the job is done, download:
   - **leads.csv**: filtered and sorted leads
   - **results.csv**: every scraped place, unfiltered

---

## 4. Website quality audit

The audit is a fast, rule-based check of each website's HTML. It doesn't take screenshots or use AI.

| Score (0-100) | What it looks at |
|---|---|
| `technical_score` | HTTPS, title, meta description, mobile viewport, H1 |
| `seo_score` | Title/description quality, headings, robots.txt, sitemap, structured data |
| `content_score` | Amount of text, copyright year freshness, stale content |
| `trust_score` | Phone/email links, social links, reviews/testimonials |
| `conversion_score` | Calls to action, booking/reservation, click-to-call, email |
| **`website_score`** | Weighted overall score (lower means a worse website and a better lead) |
| `opportunity_score` | Website weakness weighted by review count and rating (higher means a better lead) |
| `audit_notes` | Human-readable findings |

**Special cases**
- **Unreachable or broken sites** (timeout, HTTP errors) score **0**. HTTP 403/429 may be bot protection, so check those manually.
- **Generic or third-party "websites"** score **0** without being fetched. Examples:
  - Social profiles: Instagram, Facebook, TikTok, YouTube, X, WhatsApp
  - Link-in-bio pages: Linktree, Carrd
  - Free blog or site-builder pages: Blogspot, WordPress.com, Wix, Weebly, Google Sites, business.site
  - Google links: g.page
  - Directory and ordering pages: Yelp, DoorDash, Uber Eats, Grubhub, OpenTable

  The full list is `genericSiteDomains` in [cmd/webui/audit.go](cmd/webui/audit.go). Add domains there and rebuild.

### Output sorting and columns (`leads.csv`)

- Businesses with **no website** come first.
- The rest are sorted by **`website_score` ascending**, so the worst websites are at the top.
- Columns, in order: `Outcome` (blank, for you to fill in), `Google Map Link`, `title`, `category`, `address`, `website`, `phone`, `plus_code`, `review_count`, `review_rating`, `timezone`. When the audit is enabled, these follow: `website_score`, `technical_score`, `seo_score`, `content_score`, `trust_score`, `conversion_score`, `opportunity_score`, `audit_notes`.
- `website_score` is blank for rows with no website. Without the audit there are no score columns, but no-website rows still come first.
- `results.csv` keeps every raw scraper column.

---

## 5. Command-line usage (no Web UI)

```powershell
$env:Path += ";C:\Program Files\Go\bin"

# 1. Scrape (one query per line in the input file)
.\google-maps-scraper.exe -input example-queries.txt -results results.csv -depth 1 -c 4 -exit-on-inactivity 3m

# 2. Filter with the PowerShell script
.\scripts\filter-leads.ps1 -InputFile results.csv -OutputFile leads.csv -NoWebsite -HasPhone -MaxReviews 10
```

`filter-leads.ps1` parameters: `-NoWebsite`, `-TreatSocialAsNoWebsite`, `-NoPhone`, `-HasPhone`, `-MaxReviews <int>`, `-MaxRating <double>`, and `-MatchAll` (AND instead of OR).

> The website audit, score filters and sorting are only available in the **Web UI**.

---

## 6. Output locations

Each Web UI job gets its own folder: `webui-data\<job-id>\`

| File | Contents |
|---|---|
| `queries.txt` | The queries you submitted |
| `results.csv` | Raw scrape output |
| `leads.csv` | Filtered and sorted leads (with audit columns if enabled) |
| `scraper.log` | Scraper log, the first place to look if a job fails |

---

## 7. Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `go` is not recognized | Run `$env:Path += ";C:\Program Files\Go\bin"` in the terminal |
| UI didn't change after a rebuild | Stop and restart `webui.exe`, then hard-refresh the browser (Ctrl+F5) |
| `go build` fails with "access denied" on `webui.exe` | `webui.exe` is still running. Stop it first |
| Job stays in `scraping` for 1-3 min after the log says "scrapemate exited" | Normal on Windows: Chrome/Playwright is slow to shut down. Keep waiting |
| Job finished with 0 leads | Check `results.csv`. If it's empty, check `scraper.log`. Otherwise your filters are too strict (see the AND/AND mistake above) |
| Many sites show `HTTP 403` in `audit_notes` | Bot protection (e.g. Cloudflare) blocked the audit. The site may be fine, so check it manually |
| Orphaned `chrome.exe` processes | `Get-Process chrome \| Stop-Process` (this closes your own Chrome too) |

---

## 8. Changes compared to upstream

- **Windows fix:** the vendored `thirdparty/scrapemate` drops the Linux-only Chrome flags `--single-process` and `--no-zygote` on Windows. Without this fix, every job failed with "unexpected page type".
- **Inactivity fix:** broad queries whose first job takes more than a minute are no longer killed early as "inactive". This premature exit produced an empty CSV and the error `reading csv header: EOF`.
- **Web UI** (`cmd/webui`): query form, per-filter AND/OR connectors, website audit, generic-site detection, sorted output, cancel support.
- **`scripts/filter-leads.ps1`**: standalone CSV filter.
- **`plugins/leadfilter`**: Go writer plugin. It only works on Linux or Docker, because Go plugins aren't supported on Windows.

### Development

```powershell
go test ./cmd/webui/     # Web UI filter, audit and sorting tests
go vet ./cmd/webui/
```
