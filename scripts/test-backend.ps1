# Run backend tests in Docker (Postgres + Redis + Go 1.25). Needs Docker Desktop running.
# Usage: .\scripts\test-backend.ps1 [-GoArgs "./internal/ledger -race -count=1"] [-Db agent1]
#
# Why Docker: Windows Application Control blocks Go-built test executables on the dev machine.
# Why -Db: several people or agents can run tests at the same time. They share one Postgres
# container but each -Db name gets its own database (created and migrated on demand), so
# parallel runs cannot deadlock each other or steal each other's outbox events. The default
# database "HPay" is the shared one used by a single developer.
param(
  [string]$GoArgs = "./... -count=1",
  [string]$Db = "HPay",
  # Optional: pin the test container to some CPUs, e.g. "0-3". runtime.NumCPU() then reports 4, so the
  # argon2 tests (64 MiB per hash, one per CPU, several times that under -race) fit in a machine with
  # little free RAM; without it a full -race run of internal/auth could take Docker down. Empty = all CPUs.
  [string]$CpuSet = ""
)
$ErrorActionPreference = "Continue"   # docker writes status lines to stderr
if ($Db -notmatch '^[A-Za-z][A-Za-z0-9_]{0,40}$') { throw "invalid -Db name '$Db' (letters, digits, underscore)" }
$root = Split-Path $PSScriptRoot -Parent
Push-Location "$root\src\backend"
try {
  docker compose -p hpay up -d postgres redis 2>&1 | Out-Null
  # Right after Docker Desktop starts, Postgres is up but not ready: CREATE DATABASE and the tests then
  # fail with "database does not exist". Wait for it (up to about 60 s).
  $ready = $false
  for ($i = 0; $i -lt 30; $i++) {
    docker exec hpay-postgres-1 pg_isready -U HPay 2>$null | Out-Null
    if ($LASTEXITCODE -eq 0) { $ready = $true; break }
    Start-Sleep -Seconds 2
  }
  if (-not $ready) { Write-Error "postgres container is not ready (is Docker Desktop running?)"; exit 2 }
  if ($Db -ne "HPay") {
    $exists = docker exec hpay-postgres-1 psql -U HPay -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname='$Db'" 2>$null
    if (-not $exists) { docker exec hpay-postgres-1 psql -U HPay -d postgres -c "CREATE DATABASE $Db" 2>&1 | Out-Null }
  }
  $mig = "postgres://HPay:HPay@postgres:5432/${Db}?sslmode=disable"
  docker run --rm --network hpay_default -v "${PWD}\db\migrations:/migrations" migrate/migrate:v4.17.1 -path=/migrations -database $mig up 2>&1 | Select-Object -Last 2
  $cpuArgs = @(); if ($CpuSet) { $cpuArgs = @("--cpuset-cpus=$CpuSet") }
  docker run --rm @cpuArgs --network hpay_default `
    -v "${PWD}:/src" -v "$root\src\admin\src\stores:/admin-stores:ro" -v "$root\scripts\test-backend.sh:/run-tests.sh" `
    -v hpay-gomod:/go/pkg/mod -v hpay-gobuild:/root/.cache/go-build `
    -e TEST_DATABASE_URL=$mig -e REDIS_ADDR=redis:6379 -e TEST_REDIS_ADDR=redis:6379 -e APP_ENV=ci -e ADMIN_STORE_FILE=/admin-stores/admin.ts -e GOFLAGS=-buildvcs=false -e TEST_DB_MAX_CONNS=$env:TEST_DB_MAX_CONNS -e LOAD_USERS=$env:LOAD_USERS -e LOAD_WORKERS=$env:LOAD_WORKERS -e LOAD_SECONDS=$env:LOAD_SECONDS `
    golang:1.26 bash /run-tests.sh @($GoArgs -split ' ') 2>&1 | Tee-Object -Variable testOutput
  $goExit = $LASTEXITCODE

  # Guard against a false green. Only meaningful for a verbose run (-v): without -v there are no
  # "--- PASS" lines to count, so the checks are skipped.
  if ($GoArgs -match '(^|\s)-v(\s|$)') {
    $text = ($testOutput | Out-String)
    $passes = ([regex]::Matches($text, '(?m)^\s*--- PASS')).Count
    $problems = @()
    if ($passes -eq 0) { $problems += "no test ran (0 '--- PASS' lines)" }
    if ($text -match 'TEST_REDIS_ADDR not set') { $problems += "a Redis-backed test leg was skipped (TEST_REDIS_ADDR not set)" }
    if ($text -match 'does not exist \(SQLSTATE 3D000\)') { $problems += "tests could not reach their database (SQLSTATE 3D000)" }
    if ($text -match '(?m)^\s*--- SKIP') { $problems += "some tests were skipped (--- SKIP)" }
    if ($problems.Count -gt 0) {
      Write-Host ("test-backend: NOT A CLEAN GREEN: " + ($problems -join "; ")) -ForegroundColor Yellow
      if ($goExit -eq 0) { $goExit = 3 }
    } else {
      Write-Host "test-backend: $passes tests passed, none skipped, redis legs ran" -ForegroundColor Green
    }
  }
  exit $goExit
} finally { Pop-Location }