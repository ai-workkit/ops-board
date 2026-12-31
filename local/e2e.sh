#!/usr/bin/env bash
# 제안, 승인, 실행을 실제 실행 파일로 이어 한 번 확인한다. 쓰는 법과 범위는 README.md 「승인부터 실행까지」
# 사용법: local/e2e.sh [ontology, bot-approval, bot-guard가 있는 폴더]. 없으면 세 저장소의 main을 임시 폴더에 받는다
# 필요한 것: docker, go, cargo, openssl, git. DB, 키, 포트는 모두 이 실행에서만 쓰고 끝나면 지운다
set -euo pipefail
cd "$(dirname "$0")/.."

work=$(mktemp -d) db=ops-board-e2e-$$
cleanup() {
  docker rm -f "$db" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT
mkdir -p "$work/bin"

src=${1:-}
if [ -z "$src" ]; then
  src=$work/src
  for repo in ontology bot-approval bot-guard; do
    git clone -q --depth 1 "https://github.com/ai-workkit/$repo" "$src/$repo"
  done
fi
src=$(cd "$src" && pwd)

echo '빌드'
go build -p 3 -o "$work/bin/opsboard" ./cmd/opsboard
go build -p 3 -o "$work/bin/accessgen" ./local/accessgen
(cd "$src/ontology" && go build -p 3 -o "$work/bin/ontology-api" ./cmd/api)
(cd "$src/bot-approval" && go build -p 3 -o "$work/bin/" ./cmd/approval-gate ./cmd/approval-pubkey)
export CARGO_INCREMENTAL=0 CARGO_TARGET_DIR=${CARGO_TARGET_DIR:-$work/target}
(cd "$src/bot-guard" && cargo build -q -j 3 --locked --bin bot-guard)
cp "$CARGO_TARGET_DIR/debug/bot-guard" "$work/bin/"

# 역할과 마이그레이션은 ontology의 통합 테스트가 고정한 bot-deploy 판으로 적용한다.
deploy=$(grep -oE 'bot-deploy@[0-9a-f]{40}' "$src/ontology/internal/pgtest/pgtest.go" | head -1)
GOBIN=$work/bin go install "github.com/ai-workkit/bot-deploy/tools/migrate@${deploy#*@}"
roles=$(go mod download -json "github.com/ai-workkit/$deploy" | sed -n 's/^[[:space:]]*"Dir": "\(.*\)",*$/\1/p')/sql/roles

echo '임시 Postgres'
password=$(openssl rand -hex 16)
printf '%s' "$password" >"$work/password"
chmod 600 "$work/password"
docker run -d --name "$db" --memory 512m -e POSTGRES_PASSWORD="$password" -p 127.0.0.1::5432 postgres:18.7 >/dev/null
"$src/ontology/tools/postgres-tls.sh" "$db" "$work/tls"
docker cp -q "$roles" "$db:/tmp/roles"
passwords=()
for role in ontology ontology_analyst ontology_api ontology_derive ontology_sync; do passwords+=(-e "PASSWORD_$role=$password"); done
sql() { docker exec -i "${passwords[@]}" "$db" psql -qX -v ON_ERROR_STOP=1 -U postgres "$@" >/dev/null; }
sql -c 'CREATE DATABASE ontology'
sql -f /tmp/roles/create/ontology.sql
sql -c 'ALTER DATABASE ontology OWNER TO ontology'
port=$(docker port "$db" 5432 | head -1 | sed 's/.*://')
MIGRATE_SERVICE=ontology MIGRATE_RELEASE=e2e MIGRATE_PASSWORD_FILE=$work/password \
  PGHOST=127.0.0.1 PGPORT=$port PGDATABASE=ontology PGUSER=ontology PGSSLMODE=verify-full PGSSLROOTCERT=$work/tls/server.crt \
  "$work/bin/migrate" up -dir "$src/ontology/migrations" >"$work/migrate.log" 2>&1 || { cat "$work/migrate.log" >&2; exit 1; }
sql -d ontology -c 'SET ROLE ontology' -f /tmp/roles/ontology.sql

echo '제안 → 승인 → 실행'
E2E_BIN=$work/bin E2E_ONTOLOGY=$src/ontology E2E_DB=$db \
  E2E_DATABASE_URL="postgres://ontology_api:$password@127.0.0.1:$port/ontology?sslmode=verify-full&sslrootcert=$work/tls/server.crt" \
  go test -count=1 -tags e2e -v ./local/e2e
