# Regenerate the artifact signing fixture consumed by hd-runner's cross-lang gate.
#
# Usage:
#   .\scripts\gen-artifact-fixture.ps1
#
# Run this whenever you change:
#   - internal/market/format.go (BuildDigests / Sign / digest format)
#   - internal/market/pack.go (package layout: which files go into pkg.zip)
#   - crates/hd-runner/src/installer/verify.rs (what payload is signed/verified)
#
# CI fails if regenerating produces a non-empty git diff: that means the signing
# semantics changed but the fixture was not regenerated and committed, so the
# Rust side would silently drift out of sync.
#
# Why this gate exists: server and client unit tests each pass in isolation while
# disagreeing with each other (see the R1 defect). The only reliable check is
# "regenerate with the current server implementation, then diff the bytes".
#
# NOTE: ASCII-only on purpose. Windows PowerShell 5.1 reads BOM-less UTF-8 as
# ANSI, and multibyte CJK bytes break the parser.

$ErrorActionPreference = 'Stop'

$root = Split-Path -Parent $PSScriptRoot
$out = Join-Path $root '..\harness_desktop\crates\hd-runner\tests\fixtures\artifact'
$parent = Split-Path -Parent (Split-Path -Parent (Split-Path -Parent $out))

if (-not (Test-Path $parent)) {
    Write-Error "Target repo not found; expected harness_desktop beside harness_go: $out"
    exit 1
}

Push-Location $root
go run scripts/gen-artifact-fixture.go -out $out
$code = $LASTEXITCODE
Pop-Location

if ($code -ne 0) {
    Write-Error "artifact fixture generation failed (exit $code)"
    exit $code
}

Write-Host "artifact fixture synced to $out"
