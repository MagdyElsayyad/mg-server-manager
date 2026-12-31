# Runs inside a PostgreSQL container: docker exec <id> sh -c "<this file>" db <action>.
# The sign-in comes from the container's own environment and stays there. This text is
# fixed: nothing from the panel or from Docker is ever put into it.
set -eu
value() { # name of a variable, its _FILE variable's value
  if [ -n "$1" ]; then printf '%s' "$1"; elif [ -n "$2" ]; then cat "$2"; fi
}
PGUSER=$(value "${POSTGRES_USER:-}" "${POSTGRES_USER_FILE:-}")
PGPASSWORD=$(value "${POSTGRES_PASSWORD:-}" "${POSTGRES_PASSWORD_FILE:-}")
PGUSER=${PGUSER:-postgres}
PGDATABASE=postgres
PGCONNECT_TIMEOUT=15
export PGUSER PGPASSWORD PGDATABASE PGCONNECT_TIMEOUT
unset PGHOST PGHOSTADDR PGSERVICE PGOPTIONS

case "$1" in
user)
  printf '%s' "$PGUSER"
  ;;
dump)
  # The dump must not outlive the job that reads it.
  limit=
  if command -v timeout >/dev/null 2>&1; then limit="timeout 21600"; fi
  exec $limit pg_dumpall --no-password --no-tablespaces
  ;;
tables)
  # A name goes to psql as PGDATABASE, never as an argument: there it could be read as a
  # connection string.
  psql -XAtq -c "select datname from pg_database where datallowconn and not datistemplate order by 1" |
    while IFS= read -r db; do
      PGDATABASE=$db psql -XAtq -F "$(printf '\t')" -c "select 'tables', count(*), translate(current_database(), E'\n\r\t', '   ')
        from pg_class c join pg_namespace n on n.oid = c.relnamespace
        where c.relkind in ('r', 'p') and n.nspname !~ '^pg_' and n.nspname <> 'information_schema'
          and not exists (select 1 from pg_depend d
            where d.classid = 'pg_class'::regclass and d.objid = c.oid and d.deptype = 'e')" </dev/null
    done
  ;;
ready)
  # Over TCP: while the image sets the server up, it listens on the socket only.
  pg_isready -q -h 127.0.0.1
  ;;
restore)
  # The new server already has its first role, so the dump's line that makes it is left
  # out. That line comes before the first \connect; the rest is passed on untouched.
  first=$(psql -XAtq -c "select 'CREATE ROLE ' || quote_ident(current_user) || ';'")
  {
    while IFS= read -r line; do
      [ "$line" != "$first" ] || break
      printf '%s\n' "$line"
      case "$line" in '\connect '*) break ;; esac
    done
    cat
  } | psql -Xq -v ON_ERROR_STOP=1 -v VERBOSITY=terse >/dev/null
  ;;
esac
