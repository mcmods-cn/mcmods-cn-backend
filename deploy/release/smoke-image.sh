#!/usr/bin/env bash
set -euo pipefail
ref=$1
arch=$2
docker pull "$ref"
test "$(docker image inspect -f '{{.Architecture}} {{.Config.User}}' "$ref")" = "$arch 65532:65532"
net="mcmods-smoke-$(openssl rand -hex 6)"
cleanup() {
  docker rm -f "$net-api" "$net-db" >/dev/null 2>&1 || true
  docker network rm "$net" >/dev/null
}
docker network create "$net" >/dev/null
trap cleanup EXIT
export POSTGRES_PASSWORD="$(openssl rand -hex 20)" JWT_SECRET="$(openssl rand -hex 32)" SETTINGS_ENCRYPTION_KEY="$(openssl rand -hex 32)"
export DATABASE_URL="postgres://postgres:$POSTGRES_PASSWORD@pg:5432/smoke?sslmode=disable"
docker run --detach --network "$net" --network-alias pg --name "$net-db" -e POSTGRES_PASSWORD -e POSTGRES_DB=smoke postgres:18.6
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
docker stop -t 75 "$net-api"
test "$(docker inspect -f '{{.State.ExitCode}}' "$net-api")" = 0
