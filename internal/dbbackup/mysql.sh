# Runs inside a MySQL or MariaDB container: docker exec <id> sh -c "<this file>" db <action>.
# root's password comes from the container's own environment and stays there. This text is
# fixed: nothing from the panel or from Docker is ever put into it.
set -eu
client=mysql dump=mysqldump admin=mysqladmin
if command -v mariadb-dump >/dev/null 2>&1; then client=mariadb dump=mariadb-dump admin=mariadb-admin; fi

pw=${MARIADB_ROOT_PASSWORD:-${MYSQL_ROOT_PASSWORD:-}}
file=${MARIADB_ROOT_PASSWORD_FILE:-${MYSQL_ROOT_PASSWORD_FILE:-}}
if [ -z "$pw" ] && [ -n "$file" ]; then pw=$(cat "$file"); fi
if [ -z "$pw" ] && [ -z "${MARIADB_ALLOW_EMPTY_ROOT_PASSWORD:-}${MYSQL_ALLOW_EMPTY_PASSWORD:-}" ] && [ "$1" != ready ]; then
  echo "root's password is not in this container's environment (MYSQL_ROOT_PASSWORD or MARIADB_ROOT_PASSWORD)" >&2
  exit 1
fi
# In the environment, not an argument: arguments show in the process list.
export MYSQL_PWD="$pw"
unset MYSQL_HOST

case "$1" in
user)
  printf root
  ;;
dump)
  # The dump must not outlive the job that reads it.
  limit=
  if command -v timeout >/dev/null 2>&1; then limit="timeout 21600"; fi
  gtid=
  if [ "$dump" = mysqldump ] && mysqldump --help 2>/dev/null | grep -q set-gtid-purged; then gtid=--set-gtid-purged=OFF; fi
  exec $limit "$dump" -uroot --all-databases --single-transaction --quick --routines --events --triggers \
    --hex-blob --default-character-set=utf8mb4 --max-allowed-packet=1G $gtid
  ;;
tables)
  "$client" -uroot -N -B -e "select 'tables', count(t.table_name), s.schema_name
    from information_schema.schemata s left join information_schema.tables t
      on t.table_schema = s.schema_name and t.table_type = 'BASE TABLE'
    where s.schema_name not in ('mysql', 'sys', 'information_schema', 'performance_schema')
    group by s.schema_name order by s.schema_name"
  ;;
ready)
  # Over TCP: while the image sets the server up, it listens on the socket only.
  "$admin" -uroot --protocol=tcp -h 127.0.0.1 --connect-timeout=5 ping >/dev/null 2>&1
  ;;
restore)
  "$client" -uroot --binary-mode --max-allowed-packet=1G >/dev/null
  ;;
esac
