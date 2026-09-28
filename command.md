How to run : 

$env:Path += ";C:\Program Files\Go\bin"

# 1. Scrape (one query per line, e.g. example-queries.txt for multi-city)
.\google-maps-scraper.exe -input example-queries.txt -results results.csv -depth 1 -c 4 -exit-on-inactivity 3m

# 2. Filter
.\scripts\filter-leads.ps1 -InputFile results.csv -OutputFile leads.csv -NoWebsite -NoPhone -MaxReviews 10




Open Web UI

$env:Path += ";C:\Program Files\Go\bin"
go build -o webui.exe ./cmd/webui
.\webui.exe

Then open 
http://127.0.0.1:8090