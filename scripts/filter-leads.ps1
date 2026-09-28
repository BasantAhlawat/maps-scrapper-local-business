<#
.SYNOPSIS
  Filters google-maps-scraper CSV/JSON output down to "opportunity" leads:
  missing website, missing phone, low review count, and/or low rating.

.EXAMPLE
  ./scripts/filter-leads.ps1 -InputFile results.csv -OutputFile leads.csv -NoWebsite -NoPhone

.EXAMPLE
  # AND semantics: only leads with no website AND fewer than 5 reviews
  ./scripts/filter-leads.ps1 -InputFile results.csv -OutputFile leads.csv -NoWebsite -MaxReviews 5 -MatchAll

.EXAMPLE
  # Social-media-only "website" (Facebook/Instagram page instead of a real site) also counts as no website
  ./scripts/filter-leads.ps1 -InputFile results.csv -OutputFile leads.csv -NoWebsite -TreatSocialAsNoWebsite
#>
param(
    [Parameter(Mandatory = $true)]
    [string]$InputFile,
    [Parameter(Mandatory = $true)]
    [string]$OutputFile,
    [switch]$NoWebsite,
    [switch]$TreatSocialAsNoWebsite,
    [switch]$NoPhone,
    [switch]$HasPhone,
    [Nullable[int]]$MaxReviews = $null,
    [Nullable[double]]$MaxRating = $null,
    [switch]$MatchAll
)

$ErrorActionPreference = "Stop"

$socialDomains = @("facebook.com", "instagram.com", "linktr.ee", "twitter.com", "x.com")

function Test-IsSocialOnly {
    param([string]$Website)
    if ([string]::IsNullOrWhiteSpace($Website)) { return $false }
    foreach ($domain in $socialDomains) {
        if ($Website -match [regex]::Escape($domain)) { return $true }
    }
    return $false
}

function Test-Matches {
    param($Row)

    $conditions = @()

    if ($NoWebsite) {
        $noSite = [string]::IsNullOrWhiteSpace($Row.website)
        if ($TreatSocialAsNoWebsite -and -not $noSite) {
            $noSite = Test-IsSocialOnly $Row.website
        }
        $conditions += $noSite
    }

    if ($NoPhone) {
        $conditions += [string]::IsNullOrWhiteSpace($Row.phone)
    }

    if ($HasPhone) {
        $conditions += -not [string]::IsNullOrWhiteSpace($Row.phone)
    }

    if ($null -ne $MaxReviews) {
        $count = 0
        [void][int]::TryParse($Row.review_count, [ref]$count)
        $conditions += ($count -le $MaxReviews)
    }

    if ($null -ne $MaxRating) {
        $rating = 0.0
        [void][double]::TryParse($Row.review_rating, [ref]$rating)
        $conditions += ($rating -gt 0 -and $rating -le $MaxRating)
    }

    if ($conditions.Count -eq 0) { return $true }

    if ($MatchAll) {
        return -not ($conditions -contains $false)
    }

    return $conditions -contains $true
}

$rows = Import-Csv -Path $InputFile
$leads = $rows | Where-Object { Test-Matches $_ }

$leads | Export-Csv -Path $OutputFile -NoTypeInformation

Write-Host "Read $($rows.Count) leads, kept $($leads.Count) matching the criteria -> $OutputFile" -ForegroundColor Green
