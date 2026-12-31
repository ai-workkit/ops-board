#!/usr/bin/env bash
# cmd/opsboard/testdata/replay.json의 Prometheus 응답을 실제 Prometheus로 다시 받는다. 필요한 것: docker, go
# 볼륨, 컨테이너, 포트는 이 실행에서만 쓰고 끝나면 지운다
set -euo pipefail
cd "$(dirname "$0")/.."

name=ops-board-replay-$$
image=$(sed -n 's/^ *image: \(prom\/prometheus:.*\)$/\1/p' local/compose.yaml)
cleanup() {
  docker rm -f "$name" >/dev/null 2>&1 || true
  docker volume rm "$name" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# 2026-12-20 00:00부터 6시간, 1분마다 요청 100건. 평소 오류 1%, 01:00과 01:30에 3분씩 6%(잡음),
# 03:00부터 30분 8%와 04:30부터 30분 30%(장애). search는 03:10에 3분만 6%
awk 'function series(name, service, value) {
    lines[name] = lines[name] sprintf("%s_total{service=\"%s\"} %d %d\n", name, service, value, t)
  }
  BEGIN {
    for (m = 0; m <= 360; m++) {
      t = 1797724800 + m * 60
      noise = m >= 60 && m < 63 || m >= 90 && m < 93
      order += noise ? 6 : m >= 180 && m < 210 ? 8 : m >= 270 && m < 300 ? 30 : 1
      search += m >= 190 && m < 193 ? 6 : 1
      series("shop_errors", "order", order)
      series("shop_errors", "search", search)
      series("shop_requests", "order", (m + 1) * 100)
      series("shop_requests", "search", (m + 1) * 100)
    }
    for (name in lines) printf "# TYPE %s counter\n%s", name, lines[name]
    print "# EOF"
  }' |
  docker run --rm -i -v "$name:/prometheus" --entrypoint sh "$image" \
    -c 'cat >/tmp/metrics && promtool tsdb create-blocks-from openmetrics /tmp/metrics /prometheus' >/dev/null

docker run -d --name "$name" --memory 512m -v "$name:/prometheus" -p 127.0.0.1::9090 "$image" \
  --config.file=/etc/prometheus/prometheus.yml --storage.tsdb.path=/prometheus --storage.tsdb.retention.time=100y >/dev/null
url=http://$(docker port "$name" 9090 | head -1)
for _ in $(seq 60); do
  curl -fsS "$url/-/ready" >/dev/null 2>&1 && break
  sleep 1
done
mkdir -p cmd/opsboard/testdata
rm -f cmd/opsboard/testdata/replay.json
REPLAY_PROMETHEUS=$url go test -count=1 -run '^TestReplay' ./cmd/opsboard
