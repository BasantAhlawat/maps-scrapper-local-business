<#
.SYNOPSIS
  Builds the google-maps-scraper image (with the leadfilter plugin baked in)
  and runs a scrape, keeping only "opportunity" leads (missing website,
  missing phone, low review count/rating) in the output file.

.EXAMPLE
  ./scripts/run-leadfilter.ps1 -InputFile example-queries.txt -NoWebsite -NoPhone -MaxReviews 10

.EXAMPLE
  # AND semantics: only leads with no website AND fewer than 5 reviews
  ./scripts/run-leadfilter.ps1 -InputFile queries.txt -NoWebsite -MaxReviews 5 -MatchAll
#>
param(
    [string]$InputFile = "example-queries.txt",
    [string]$OutputDir = "gmaps-output",
    [string]$OutputFile = "filtered_results.csv",
    [ValidateSet("csv", "json")]
    [string]$Format = "csv",
    [switch]$NoWebsite,
    [switch]$NoPhone,
    [Nullable[int]]$MaxReviews = $null,
    [Nullable[double]]$MaxRating = $null,
    [switch]$MatchAll,
    [string]$Depth = "1",
    [string]$Concurrency = "4",
    [string]$ImageTag = "google-maps-scraper:leadfilter",
    [switch]$SkipBuild
)

$ErrorActionPreference = "Stop"
$repoRoot = Split-Path -Parent $PSScriptRoot

if (-not $SkipBuild) {
    Write-Host "Building $ImageTag from Dockerfile.leadfilter ..." -ForegroundColor Cyan
    docker build -f "$repoRoot/Dockerfile.leadfilter" -t $ImageTag $repoRoot
    if ($LASTEXITCODE -ne 0) { throw "docker build failed" }
}

New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null

$inputAbs = (Resolve-Path $InputFile).Path
$outputAbs = (Resolve-Path $OutputDir).Path

$envArgs = @(
    "-e", "GMAPS_FILTER_OUTPUT=/out/$OutputFile",
    "-e", "GMAPS_FILTER_FORMAT=$Format"
)
if ($NoWebsite)          { $envArgs += @("-e", "GMAPS_FILTER_NO_WEBSITE=true") }
if ($NoPhone)            { $envArgs += @("-e", "GMAPS_FILTER_NO_PHONE=true") }
if ($null -ne $MaxReviews) { $envArgs += @("-e", "GMAPS_FILTER_MAX_REVIEWS=$MaxReviews") }
if ($null -ne $MaxRating)  { $envArgs += @("-e", "GMAPS_FILTER_MAX_RATING=$MaxRating") }
if ($MatchAll)           { $envArgs += @("-e", "GMAPS_FILTER_MATCH_ALL=true") }

Write-Host "Running scrape with leadfilter plugin ..." -ForegroundColor Cyan

docker run --rm `
    -v "gmaps-playwright-cache:/opt" `
    -v "${inputAbs}:/queries.txt:ro" `
    -v "${outputAbs}:/out" `
    @envArgs `
    $ImageTag `
    -input /queries.txt `
    -writer /plugins:LeadFilterWriter `
    -depth $Depth `
    -c $Concurrency `
    -exit-on-inactivity 3m

Write-Host "Done. Filtered leads written to $OutputDir/$OutputFile" -ForegroundColor Green
