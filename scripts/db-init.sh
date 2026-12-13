#!/usr/bin/env bash
# Create the local factory database and the akf_app / akf_operator roles when
# they are missing. Idempotent. Used by `make db-init`.
#
# Connection (first match wins):
#   AKF_TEST_ADMIN_DSN
#   AKF_INSTALLER_DATABASE_URL
#   DATABASE_URL
#   libpq defaults (PGHOST, PGPORT, PGUSER, PGPASSWORD, PG*) with database
#   name from PGDATABASE or AKF_DB_NAME, defaulting to "akf"
#
# The script connects as a role that can CREATE DATABASE and CREATE ROLE
# (typically a superuser). It never prints a password.
set -euo pipefail

DB_NAME="${AKF_DB_NAME:-${PGDATABASE:-akf}}"
case "$DB_NAME" in
  *[!a-zA-Z0-9_]* )
    echo "AKF_DB_NAME must be a simple identifier (letters, digits, underscore)" >&2
    exit 1
    ;;
esac

admin_dsn() {
  if [[ -n "${AKF_TEST_ADMIN_DSN:-}" ]]; then
    printf '%s' "$AKF_TEST_ADMIN_DSN"
    return
  fi
  if [[ -n "${AKF_INSTALLER_DATABASE_URL:-}" ]]; then
    printf '%s' "$AKF_INSTALLER_DATABASE_URL"
    return
  fi
  if [[ -n "${DATABASE_URL:-}" ]]; then
    printf '%s' "$DATABASE_URL"
    return
  fi
  # Empty means: use libpq defaults (peer/socket auth on many local installs).
  printf ''
}

# Point a URL or libpq connection at another database name (for CREATE DATABASE).
with_dbname() {
  local dsn="$1"
  local name="$2"
  if [[ -z "$dsn" ]]; then
    printf 'dbname=%s' "$name"
    return
  fi
  if [[ "$dsn" == postgres://* || "$dsn" == postgresql://* ]]; then
    # Replace the path database: .../dbname?query -> .../name?query
    local scheme="${dsn%%://*}://"
    local rest="${dsn#*://}"
    local authority="${rest%%/*}"
    local path_and_query="${rest#"$authority"}"
    local query=""
    if [[ "$path_and_query" == *"?"* ]]; then
      # Literal '?': unescaped '?' is a single-character glob in ${var#*?}.
      query="?${path_and_query#*\?}"
    fi
    printf '%s%s/%s%s' "$scheme" "$authority" "$name" "$query"
    return
  fi
  # Keyword/value form: drop dbname= and set it.
  local cleaned
  cleaned="$(printf '%s' "$dsn" | sed -E 's/(^|[[:space:]])dbname=[^[:space:]]*//g')"
  printf '%s dbname=%s' "$cleaned" "$name"
}

psql_c() {
  local conn="$1"
  shift
  psql "$conn" -v ON_ERROR_STOP=1 "$@"
}

DSN="$(admin_dsn)"
MAINT="$(with_dbname "$DSN" "${AKF_MAINTENANCE_DB:-postgres}")"
TARGET="$(with_dbname "$DSN" "$DB_NAME")"

# CREATE DATABASE cannot run inside a transaction block.
exists="$(psql_c "$MAINT" -Atq -c "SELECT 1 FROM pg_database WHERE datname = '${DB_NAME}'")"
if [[ "$exists" != "1" ]]; then
  echo "creating database ${DB_NAME}"
  psql_c "$MAINT" -c "CREATE DATABASE ${DB_NAME}"
else
  echo "database ${DB_NAME} already exists"
fi

psql_c "$TARGET" -c "
DO \$\$ BEGIN
  CREATE ROLE akf_app LOGIN PASSWORD 'akf' NOSUPERUSER NOBYPASSRLS;
EXCEPTION WHEN duplicate_object THEN NULL;
END \$\$;
GRANT CONNECT ON DATABASE ${DB_NAME} TO akf_app;
GRANT USAGE ON SCHEMA public TO akf_app;
DO \$\$ BEGIN
  CREATE ROLE akf_operator LOGIN PASSWORD 'akf' NOSUPERUSER NOBYPASSRLS;
EXCEPTION WHEN duplicate_object THEN NULL;
END \$\$;
GRANT CONNECT ON DATABASE ${DB_NAME} TO akf_operator;
GRANT USAGE ON SCHEMA public TO akf_operator;
"
echo "roles akf_app and akf_operator are ready on ${DB_NAME}"
