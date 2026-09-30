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

The page starts with two pickers:

- **Types of business**: 61 built-in types (Dental clinic, Plumber, Med spa / aesthetic clinic...).
- **Places**: states/provinces and major cities in **Canada**, the **United States** and **India**. Each place shows its state/province and a country badge (CA / US / IN).

How to use the pickers:
- **Pick with the keyboard:** click the box and start typing, e.g. `plumb` jumps to *Plumber* and `calg` to *Calgary*. Matching also looks at the state, country and common synonyms, so `realtor` finds *Real estate agency* and `ontario` lists Ontario's cities. Use Up/Down to move and Enter to add. Backspace on an empty box removes the last tag.
- **Pick with the mouse:** click options in the list. Click an option again, or click the x on its tag, to remove it.
- **Add your own:** if something isn't in the list, type it and choose *Add "..." as a new ...*.

Every selected type of business is searched in **every** selected place, e.g. 3 types x 2 places = 6 combinations. Some combined types search more than one term. For example, *Hotel / resort* searches both "hotel" and "resort", and *Med spa / aesthetic clinic* searches both "med spa" and "aesthetic clinic". A business found by several searches is kept only once.

> Built-in lists are in [cmd/webui/catalog.js](cmd/webui/catalog.js). Edit that file and rebuild to add types or places.

### Finding leads

The tool finds every business of the selected types in the selected places and keeps the ones that match your filters. It also reports how many of **all** the businesses found have no website.

1. **What and where**: pick the types of business and the places.
2. **Filters** (optional): tick a filter to use it and fill in its value if it has one. Leave all filters unticked to keep every business.

   | Filter | Keeps businesses where... |
   |---|---|
   | No website | the website field is blank |
   | Has a phone number | a phone number is present |
   | No phone number | the phone field is blank |
   | At most this many reviews *N* | review count <= N |
   | Rating at most *N* | rating <= N (unrated places excluded) |
   | Poor website: score at most *N* | website quality score <= N (needs the website check) |
   | Opportunity score at least *N* | opportunity score >= N (needs the website check) |

   Each ticked filter is either **Must** or **Any of**. Every **Must** filter has to match. If you use any **Any of** filters, at least one of them has to match as well.

   > **Example:** "no website **or** a poor website, with a phone number":
   > - Has a phone number: **Must**
   > - No website: **Any of**
   > - Poor website: score at most 50: **Any of**
   >
   > Setting both "No website" and "Poor website" to **Must** always gives 0 results, because a business can't have no website and also have a website score.

3. **Website quality check** (optional and slower): scores each business's website. It's ticked automatically when you use either score filter.
4. Click **Find leads**. While it runs, the status box shows:
   - a **progress bar** with *map searches done / total* (the total is known before scraping starts), businesses listed, details collected, and roughly how long is left
   - **live website stats** ("So far: N businesses, no website X%"), refreshed every 10 seconds
   - a **Cancel** button, which also closes the Chrome windows the scraper opened

   After the last search it shows "collecting the remaining business details", then "closing the browser". That last step can take a minute or two on Windows.
5. When it's done, the page shows the lead count and the **website status of all businesses found**:
   - **No website at all** (blank website field)
   - **Only a social or free page** (Instagram, Facebook, Linktree, Wix/Blogspot, Yelp, and so on)
   - **No real website** (both of the above combined)
   - **Has its own website**

   If you picked more than one combination, a second table breaks this down **per type of business and place**.
6. Downloads:
   - **Download leads (Excel)** - `leads.xlsx`, with two sheets:
     - **Leads**: the filtered, sorted leads. The header row is bold, frozen and has filter buttons, and numbers are stored as numbers.
     - **Summary**: the search you ran (types of business with the terms searched, places, coverage, depth/concurrency, filters, website check on/off, start time), the result counts, and the website stats tables above.
   - **Leads as CSV** - the same leads as `leads.csv`
   - **Everything found** - `results.csv`, all businesses found (in the selected places, without duplicates), unfiltered

### Advanced settings

By default the tool searches the **whole city** so it finds every business it can. You only need to open **Advanced settings** to change that:

| Setting | Default | Meaning |
|---|---|---|
| Coverage | **Whole city** | *Whole city*: finds each place's area on OpenStreetMap, splits it into up to 150 map areas and searches each one. Businesses Google returns from **outside** the place are left out. Places are scanned one after another, roughly 10-60 minutes each. A whole state/province works but the scan is coarse, so pick its cities for complete results. *Quick*: one search per combination (`<type> in <place>`). It takes minutes but stops at about 120 businesses per search |
| Depth | 10 | How far to scroll each result list. Higher finds more but is slower |
| Concurrency | 4 | Browser windows working in parallel (2-8) |
| Exit after inactivity | 3m | Stop when nothing new is found for this long |

Notes:
- Duplicate places are counted once. In the per-combination table, a business goes under the first search that found it.
- The area of a place is a rectangle, so whole-city mode can include a bit of neighbouring towns.
- Whole-city mode needs internet access to `nominatim.openstreetmap.org` to find each place. If a place can't be found, it is skipped and listed in the result.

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
| `queries-<run>.txt` | The searches sent to the scraper. The run is `all` in Quick mode, or `place1`, `place2`... in whole-city mode |
| `raw-<run>.csv` | Raw scraper output for that run |
| `scraper-<run>.log` | Scraper log for that run, the first place to look if a job fails |
| `results.csv` | All runs merged, without duplicates and without businesses outside the selected places |
| `leads.csv` | Filtered and sorted leads (with audit columns if enabled) |
| `leads.xlsx` | The same leads (**Leads** sheet) plus a **Summary** sheet with the search settings and website stats |

---

## 7. Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `go` is not recognized | Run `$env:Path += ";C:\Program Files\Go\bin"` in the terminal |
| UI didn't change after a rebuild | Stop and restart `webui.exe`, then hard-refresh the browser (Ctrl+F5) |
| `go build` fails with "access denied" on `webui.exe` | `webui.exe` is still running. Stop it first |
| Job stays in `scraping` for 1-3 min after the log says "scrapemate exited" | Normal on Windows: Chrome/Playwright is slow to shut down. Keep waiting |
| Job finished with 0 leads | Check `results.csv`. If it's empty, check the `scraper-*.log` files. Otherwise your filters are too strict (see the Must/Must example above) |
| Many sites show `HTTP 403` in `audit_notes` | Bot protection (e.g. Cloudflare) blocked the audit. The site may be fine, so check it manually |
| Orphaned `chrome.exe` processes | `Get-Process chrome \| Stop-Process` (this closes your own Chrome too) |
| Whole-city search fails with "could not find the area of ..." | Make the city more specific (e.g. `Springfield, Illinois`), or check that `nominatim.openstreetmap.org` isn't blocked on your network |

---

## 8. Changes compared to upstream

- **Windows fix:** the vendored `thirdparty/scrapemate` drops the Linux-only Chrome flags `--single-process` and `--no-zygote` on Windows. Without this fix, every job failed with "unexpected page type".
- **Inactivity fix:** broad queries whose first job takes more than a minute are no longer killed early as "inactive". This premature exit produced an empty CSV and the error `reading csv header: EOF`.
- **Web UI** (`cmd/webui`, page in `cmd/webui/index.html`): pick several types of business and places as tags, whole-city search, Must/Any-of filters, website quality check, generic-site detection, website stats, a progress bar with live stats, Excel output with a Summary sheet, and cancel support.
- **`scripts/filter-leads.ps1`**: standalone CSV filter.
- **`plugins/leadfilter`**: Go writer plugin. It only works on Linux or Docker, because Go plugins aren't supported on Windows.

### Development

```powershell
go test ./cmd/webui/     # Web UI filter, audit and sorting tests
go vet ./cmd/webui/
```
