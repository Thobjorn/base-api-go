#!/usr/bin/env bash

# ------------------------------------------------------------------------------
# --------------------------- OVERALL CONFIGURATION ----------------------------
# ------------------------------------------------------------------------------

set -euo pipefail
source .env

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
  echo "  all|N         : all (default) or N migrations to apply"
  exit 1
}

# ------------------------------------------------------------------------------
# ----------------------------- ARGUMENTS PARSING ------------------------------
# ------------------------------------------------------------------------------

LET_INPUT_ENV=""
LET_DIRECTION=""
LET_STEPS="all"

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
        fail "Unexcepted argument: $1"
        usage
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

if ! command -v migrate > /dev/null 2>&1; then
  fail "'migrate' not found: install go-migrate package. More information https://github.com/golang-migrate/migrate"
fi

if ! command -v just > /dev/null 2>&1; then
  fail "'just' not found: install justfile package. More information https://github.com/casey/just"
fi


# Never printed: the URL contains the database password.
if [[ -z ${DATABASE_URL:-} ]]; then
  fail "DATABASE_URL is not set (see .env.example)."
fi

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

# ------------------------------------------------------------------------------
# --- 2. Run Migrator ----------------------------------------------------------
# ------------------------------------------------------------------------------

if [[ $LET_TARGET_ENV == "local" ]]; then
  log "INFO :: [2/2] Running Local Migration With Direction : ${LET_DIRECTION}"

    case "$LET_DIRECTION" in
      up) LET_JUST_TARGET="migrate-up" ;;
      down) LET_JUST_TARGET="migrate-down" ;;
    esac

    just "$LET_JUST_TARGET" "$LET_MIGRATIONS_DIR" "$LET_STEPS" "$DATABASE_URL"
    exit 0
fi

