#!/usr/bin/env bash

# ------------------------------------------------------------------------------
# --------------------------- OVERALL CONFIGURATION ----------------------------
# ------------------------------------------------------------------------------

set -euo pipefail

MIGRATIONS_DIR="db/migrations"

# ------------------------------------------------------------------------------
# --------------------------- LOGGING CONFIGURATION ----------------------------
# ------------------------------------------------------------------------------

PREFIX="🗃️ [Migrations :: API]"

log() {
  echo "$PREFIX $*"
}

fail() {
  echo "$PREFIX ❌ $*" >&2
  exit 1
}

# ------------------------------------------------------------------------------
# ----------------------------------- USAGE ------------------------------------
# ------------------------------------------------------------------------------

usage() {
  echo "Usage: $(basename "$0") <migration-name>"
  echo "  <migration-name>  snake_case name of the migration (e.g. create_orders)"
  exit 1
}

# ------------------------------------------------------------------------------
# ----------------------------- ARGUMENTS PARSING ------------------------------
# ------------------------------------------------------------------------------

if [[ $# -lt 1 || $1 == "-h" || $1 == "--help" ]]; then
  usage
fi

NAME="$1"

if [[ ! $NAME =~ ^[a-z0-9]+(_[a-z0-9]+)*$ ]]; then
  fail "Invalid migration name '${NAME}': use snake_case (lowercase letters, digits, underscores)."
fi

# ------------------------------------------------------------------------------
# -------------------------------- REQUIREMENTS --------------------------------
# ------------------------------------------------------------------------------

if ! command -v migrate > /dev/null 2>&1; then
  fail "'migrate' not found: install go-migrate package. More information https://github.com/golang-migrate/migrate"
fi

# ------------------------------------------------------------------------------
# ------------------------------- MOVING TO REPO ROOT --------------------------
# ------------------------------------------------------------------------------

cd "$(git rev-parse --show-toplevel)"

# A second migration with the same name would make the history ambiguous.
# Plain loop and regex on purpose: compgen is missing from non-interactive
# bash builds (such as the one in the Nix dev shell), and a glob like
# *_${NAME}.up.sql would also match names ending with _${NAME}.
if [[ -d $MIGRATIONS_DIR ]]; then
  for file in "${MIGRATIONS_DIR}"/*.sql; do
    [[ -e $file ]] || continue
    if [[ $(basename "$file") =~ ^[0-9]+_${NAME}\.(up|down)\.sql$ ]]; then
      fail "A migration named '${NAME}' already exists: ${file}"
    fi
  done
fi
# ------------------------------------------------------------------------------
# ----------------------------- MIGRATION CREATION -----------------------------
# ------------------------------------------------------------------------------

log "[1/2] Create migration '${NAME}'"

mkdir -p "$MIGRATIONS_DIR"

# Timestamped version (UTC), e.g. 20261211222500_create_orders.up.sql:
# two branches can create migrations without version conflicts.
migrate create -ext sql -dir "$MIGRATIONS_DIR" -format 20060102150405 -tz UTC "$NAME" > /dev/null

log "[2/2] Migration created:"
for file in "${MIGRATIONS_DIR}"/*_"${NAME}".*.sql; do
  log "  ${file}"
done