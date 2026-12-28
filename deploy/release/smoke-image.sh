#!/usr/bin/env bash
set -euo pipefail
ref=$1
arch=$2
tools=${3:-}
fixture=""
docker pull "$ref"
test "$(docker image inspect -f '{{.Architecture}} {{.Config.User}}' "$ref")" = "$arch 65532:65532"
net="mcmods-smoke-$(openssl rand -hex 6)"
cleanup() {
  docker rm -f "$net-api" "$net-worker" "$net-db" "$net-cache" "$net-nats" "$net-nats-restore" >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null
  docker volume rm "$net-vault" >/dev/null 2>&1 || true
  if [[ -n "$fixture" ]]; then rm -f "$fixture/server.crt" "$fixture/server.key"; rmdir "$fixture"; fi
}
docker network create "$net" >/dev/null
trap cleanup EXIT
export POSTGRES_PASSWORD="$(openssl rand -hex 20)" JWT_SECRET="$(openssl rand -hex 32)" SETTINGS_ENCRYPTION_KEY="$(openssl rand -hex 32)"
export DATABASE_URL="postgres://postgres:$POSTGRES_PASSWORD@pg:5432/smoke?sslmode=disable"
docker run --detach --network "$net" --network-alias pg --network-alias postgres-restore.data.svc --name "$net-db" -e POSTGRES_PASSWORD -e POSTGRES_DB=smoke postgres:18.6
ready=false
for attempt in {1..60}; do
  if docker exec "$net-db" pg_isready -h 127.0.0.1 -d smoke -U postgres; then ready=true; break; fi
  sleep 1
done
if [[ "$ready" != true ]]; then
  echo "PostgreSQL readiness timed out after 60 attempts" >&2
  docker inspect --format '{{.State.Status}} exit={{.State.ExitCode}}' "$net-db" >&2
  exit 1
fi
options=(--network "$net" --read-only --cap-drop=ALL --security-opt=no-new-privileges
  --tmpfs /tmp:rw,noexec,nosuid,nodev,uid=65532,gid=65532,size=512m
  -e DATABASE_URL -e JWT_SECRET -e SETTINGS_ENCRYPTION_KEY -e APP_ENV=test
  -e DB_SCHEMA_MODE=verify -e APP_ROLE=all -e YGGDRASIL_ENABLED=false -e REDIS_ENABLED=false
  -e NATS_ENABLED=false -e NATS_JETSTREAM_ENABLED=false -e APP_ADDR=:8080)
docker run --rm "${options[@]}" "$ref" -image-check
docker run --rm "${options[@]}" --entrypoint /app/db-initialize "$ref"
docker run --rm "${options[@]}" --entrypoint /app/db-initialize "$ref" -verify
docker run -d "${options[@]}" --name "$net-api" -p 127.0.0.1::8080 "$ref"
endpoint="http://$(docker port "$net-api" 8080/tcp)"
for path in live ready; do
  curl -fsS --max-time 3 --retry 30 --retry-delay 1 --retry-connrefused "$endpoint/$path" | jq -e '.data.status == "alive" or .data.status == "ready"'
done
docker stop -t 95 "$net-api"
test "$(docker inspect -f '{{.State.ExitCode}}' "$net-api")" = 0
docker logs "$net-api" 2>&1 | grep 'shutdown_complete=true'
docker rm "$net-api"
[[ "$tools" == *@sha256:* ]]
fixture=$(mktemp -d)
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=pg \
  -addext 'subjectAltName=DNS:pg,DNS:postgres-restore.data.svc,DNS:nats.data.svc,DNS:nats-restore.data.svc' \
  -out "$fixture/server.crt" -keyout "$fixture/server.key" 2>/dev/null
docker cp "$fixture/server.crt" "$net-db:/tmp/server.crt"
docker cp "$fixture/server.key" "$net-db:/tmp/server.key"
docker exec "$net-db" chown postgres:postgres /tmp/server.key
docker exec "$net-db" chmod 600 /tmp/server.key
docker exec -i "$net-db" psql -U postgres -d smoke -v ON_ERROR_STOP=1 <<'SQL'
alter system set ssl_cert_file='/tmp/server.crt';
alter system set ssl_key_file='/tmp/server.key';
alter system set ssl='on';
select pg_reload_conf();
create database restore_check_smoke template template0;
SQL
export NATS_TOKEN="$(openssl rand -hex 24)" ANTI_ABUSE_HMAC_SECRET="$(openssl rand -hex 32)" ANTI_ABUSE_IP_HASH_SECRET="$(openssl rand -hex 32)"
docker run -d --name "$net-cache" --network "$net" --network-alias cache redis:7-alpine
for name in nats nats-restore; do
  docker run -d --network "$net" --network-alias "$name.data.svc" --name "$net-$name" \
    -v "$fixture:/certs:ro" --user 0:0 nats@sha256:e4bf19f15fd3218814a4e3c9e0064e1334bd8aa20d5984b9f1a0afd084f8cc00 \
    -js --tls --tlscert /certs/server.crt --tlskey /certs/server.key --auth "$NATS_TOKEN"
done
trust=(-v "$fixture/server.crt:/ca.crt:ro" -e SSL_CERT_FILE=/ca.crt -e PGSSLROOTCERT=/ca.crt)
for role in worker api; do
  docker run -d "${options[@]}" "${trust[@]}" --name "$net-$role" -p 127.0.0.1::8080 \
    -e "APP_ROLE=$role" -e ANTI_ABUSE_HMAC_SECRET -e ANTI_ABUSE_IP_HASH_SECRET \
    -e REDIS_ENABLED=true -e REDIS_REQUIRED=true -e REDIS_ADDR=cache:6379 \
    -e NATS_ENABLED=true -e NATS_JETSTREAM_ENABLED=true -e NATS_URL=tls://nats.data.svc:4222 -e NATS_TOKEN "$ref"
  endpoint="http://$(docker port "$net-$role" 8080/tcp)"
  curl -fsS --max-time 3 --retry 40 --retry-delay 1 --retry-connrefused "$endpoint/ready" | jq -e '.data.status=="ready"'
  if [[ "$role" == worker ]]; then
    curl -fsS "$endpoint/ready" | jq -e '.data.dependencies.delivery=="ready"'
  fi
done
for role in api worker; do
  docker stop -t 95 "$net-$role"
  test "$(docker inspect -f '{{.State.ExitCode}}' "$net-$role")" = 0
  docker logs "$net-$role" 2>&1 | grep 'shutdown_complete=true'
done

# Exercise the exact signed tools as the production UID against isolated peers.
docker volume create "$net-vault"
docker run --rm -v "$net-vault:/vault" --entrypoint chown postgres:18.6 65532:65532 /vault
export PGPASSWORD="$POSTGRES_PASSWORD"
generation=$(docker run --rm --read-only --network none --entrypoint /app/db-initialize "$tools" -schema-info | jq -er .generation)
maintenance=(--network "$net" --read-only --user 65532:65532 --cap-drop ALL --security-opt no-new-privileges
  --tmpfs /tmp:rw,noexec,nosuid,nodev,uid=65532,gid=65532,size=512m "${trust[@]}"
  -e BACKUP_SCOPE=smoke -e KEY_VERSION=smoke -e FROZEN=true -e FREEZE_RECEIPT="$net" -e EXPECTED_GENERATION="$generation"
  -e PGPASSWORD -e PGUSER=postgres -e NATS_TOKEN -e NATS_STREAM=MCMODS_TASKS
  -e MIN_FREE_BYTES=1048576 -e BACKUP_BUCKET=backup -e SOURCE_BUCKET=source -e INVENTORY_BATCH=smoke)
backup=(docker run --rm "${maintenance[@]}" -v "$net-vault:/vault")
"${backup[@]}" -e PGHOST=pg -e PGDATABASE=smoke "$tools" backup pg
"${backup[@]}" -e NATS_URL=tls://nats.data.svc:4222 "$tools" backup streams
objects=(--entrypoint /usr/bin/python3 -v "$PWD/deploy/release/smoke_objects.py:/app/smoke_objects.py:ro" "$tools" -B /app/smoke_objects.py)
"${backup[@]}" "${objects[@]}" backup
set_id=$("${backup[@]}" --entrypoint /usr/bin/python3 "$tools" -c 'import glob; s,=glob.glob("/vault/set-*");print(s.split("set-")[1])')
restore=(docker run --rm "${maintenance[@]}" -v "$net-vault:/vault:ro" -e RESTORE_SET_SHA256="$set_id")
"${restore[@]}" -e PGHOST=postgres-restore.data.svc -e PGDATABASE=restore_check_smoke "$tools" restore pg
"${restore[@]}" -e NATS_URL=tls://nats-restore.data.svc:4222 "$tools" restore streams
"${restore[@]}" "${objects[@]}" restore
