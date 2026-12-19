#!/usr/bin/env bash

# ------------------------------------------------------------------------------
# --------------------------- OVERALL CONFIGURATION ----------------------------
# ------------------------------------------------------------------------------

set -euo pipefail

# ------------------------------------------------------------------------------
# --------------------------- LOGGING CONFIGURATION ----------------------------
# ------------------------------------------------------------------------------

PREFIX="🗃️ [Migrations :: API]"

log() {
  echo "$PREFIX $*"
}

fail() {
  echo "$PREFIX ❌ ERROR :: $*" >&2
  exit 1
}

# ------------------------------------------------------------------------------
# ----------------------------------- USAGE ------------------------------------
# ------------------------------------------------------------------------------

usage() {
  echo "Usage: $(basename "$0") <env> [direction] [all|N]"
  echo "  env           : 'local', 'staging', 'production', or '<name>' (mapped to 'dev-<name>')"
  echo "  direction     : 'up' (default), 'down'"
  echo "  all|N         : up: all (default) or the next N; down: 1 (default), N or all"
  exit 1
}

# ------------------------------------------------------------------------------
# ----------------------------- ARGUMENTS PARSING ------------------------------
# ------------------------------------------------------------------------------

LET_INPUT_ENV=""
LET_DIRECTION="up"
# Empty by default: the justfile recipes apply their own default per direction
# (all for up, 1 for down).
LET_STEPS=""

shopt -s extglob
while [[ $# -gt 0 ]]; do
  case "$1" in
    -h | --help)
      usage
      ;;
    up | down)
      LET_DIRECTION="$1"
      shift
      ;;
    all | +([0-9]))
      LET_STEPS="$1"
      shift
      ;;
    *)
      if [[ -z $LET_INPUT_ENV ]]; then
        LET_INPUT_ENV="$1"
        shift
      else
        fail "Unexpected argument: $1 (see --help)"
      fi
      ;;
  esac
done

if [[ -z $LET_INPUT_ENV ]]; then
  usage
fi

# ------------------------------------------------------------------------------
# ---------------------------- MIGRATOR CONFIGURATION --------------------------
# ------------------------------------------------------------------------------

LET_MIGRATIONS_DIR="db/migrations"
LET_JUST_TARGET=""

# ------------------------------------------------------------------------------
# -------------------------------- REQUIREMENTS --------------------------------
# ------------------------------------------------------------------------------

if ! command -v just > /dev/null 2>&1; then
  fail "'just' not found: install justfile package. More information https://github.com/casey/just"
fi

# ------------------------------------------------------------------------------
# ------------------------------- MOVING TO REPO ROOT --------------------------
# ------------------------------------------------------------------------------

cd "$(git rev-parse --show-toplevel)"

# ------------------------------------------------------------------------------
# --- 1. Compute Target Environment --------------------------------------------
# ------------------------------------------------------------------------------

log "INFO :: [1/2] Computing Target Environment..."

if [[ $LET_INPUT_ENV == "local" ]]; then
  LET_TARGET_ENV="local"
elif [[ $LET_INPUT_ENV != "production" && $LET_INPUT_ENV != "staging" ]]; then
  LET_TARGET_ENV="dev-${LET_INPUT_ENV}"
else
  LET_TARGET_ENV="$LET_INPUT_ENV"
fi

log "INFO :: [1/2] Target Environment: ${LET_TARGET_ENV} (Direction: ${LET_DIRECTION})"

# .env is a local development file only: every other environment gets its
# variables from the platform (CI/CD, orchestrator, secret manager).
if [[ $LET_TARGET_ENV == "local" && -f .env ]]; then
  set -a
  source .env
  set +a
fi

# Never printed: the URL contains the database password.
if [[ -z ${DATABASE_URL:-} ]]; then
  fail "DATABASE_URL is not set (see .env.example)."
fi

# ------------------------------------------------------------------------------
# --- 2. Run Migrator ----------------------------------------------------------
# ------------------------------------------------------------------------------

if [[ $LET_TARGET_ENV != "local" ]]; then
  fail "Migrations for '${LET_TARGET_ENV}' are not supported yet."
fi

log "INFO :: [2/2] Running Local Migration With Direction : ${LET_DIRECTION}"

case "$LET_DIRECTION" in
  up) LET_JUST_TARGET="migrate-up" ;;
  down) LET_JUST_TARGET="migrate-down" ;;
esac

# Steps are passed only when given, so that the recipe default applies.
just "$LET_JUST_TARGET" "$LET_MIGRATIONS_DIR" "$DATABASE_URL" ${LET_STEPS:+"$LET_STEPS"}