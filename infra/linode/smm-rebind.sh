#!/usr/bin/env bash
set -euo pipefail

fail() {
  printf 'smm-rebind: %s\n' "$*" >&2
  exit 1
}

expected=${1:-}
if [[ $# -gt 1 ]] || { [[ $# -eq 1 ]] && [[ ! $expected =~ ^[1-9][0-9]*$ ]]; }; then
  fail "usage: ${0##*/} [expected-worker-count]"
fi

containers=$(docker ps --no-trunc \
  --filter label=com.docker.compose.project=smm \
  --filter status=running --format '{{.Names}} {{.ID}}')
worker_count=0
login_running=false
values=

while read -r name id; do
  if [[ $name =~ ^smm-worker-[1-9][0-9]*$ ]]; then
    worker_count=$((worker_count + 1))
  elif [[ $name == smm-login-01 ]]; then
    login_running=true
  else
    continue
  fi
  [[ $id =~ ^[0-9a-f]{64}$ ]] || fail "invalid container ID for $name"
  values+="('$name', 'worker-${id:0:12}'),"
done <<< "$containers"

[[ $worker_count -gt 0 ]] || fail "no running smm-worker-N containers found"
[[ -z $expected || $worker_count == "$expected" ]] ||
  fail "expected $expected worker replicas, found $worker_count"
[[ $login_running == true ]] || fail "smm-login-01 is not running"

# Names and IDs above are validated before entering the SQL statement.
# An error aborts the entire DO statement, including any earlier updates.
docker exec -i smm-postgres-1 psql -X -v ON_ERROR_STOP=1 -U smm -d smm <<SQL
DO \$rebind\$
DECLARE
  binding record;
BEGIN
  FOR binding IN
    SELECT * FROM (VALUES ${values%,}) AS target(name, container_id)
    ORDER BY name
  LOOP
    UPDATE worker SET container_id = binding.container_id
    WHERE name = binding.name;
    IF NOT FOUND THEN
      RAISE EXCEPTION 'Missing worker row: %', binding.name;
    END IF;
  END LOOP;
END;
\$rebind\$;
SQL

printf 'Rebound %s worker replicas and smm-login-01.\n' "$worker_count"
