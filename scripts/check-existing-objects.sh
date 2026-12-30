#!/usr/bin/env bash
# 클러스터에 이미 있는 NodePool·Machine 중 CRD 스키마의 검증 규칙(docs/operations.md "Machine 입력 검증" 참고)을
# 어기는 것을 찾아 한 줄씩 적는다. 새 CRD 를 적용하기 전에 돌려, 어기는 객체를 먼저 고친다.
# 읽기만 한다(kubectl get). 어기는 객체가 있으면 1, 없으면 0 으로 끝난다.
# 아래 세 정규식은 api/v1alpha1 의 Pattern 마커와 같아야 하고, test/crdvalidation 이 같은지 본다.
set -euo pipefail

DURATION='^[+]?(0|(([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|[µμ]s|ms|s|m|h))+)$'
MAC='^(([0-9A-Fa-f]{2}:){5}|([0-9A-Fa-f]{2}-){5})[0-9A-Fa-f]{2}$'
BROADCAST='^(((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])(:([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?)?$'

pools=$(kubectl get nodepools -o json | jq -r --arg dur "$DURATION" '
  .items[] | .metadata.name as $n | .spec as $s
  | [
      ([$s.disruption.consolidateAfter, $s.cooldown.scaleUp, $s.cooldown.scaleDown]
        | map(select(. != null and (test($dur) | not))) | select(length > 0)
        | "duration 이 Go 형식이 아니거나 음수: \(join(", "))"),
      (select(($s.minNodes // 0) > ($s.maxNodes // 9007199254740991)) | "minNodes 가 maxNodes 보다 큼"),
      (select(($s.drain.timeoutSeconds // 300) < 20) | "drain.timeoutSeconds 가 20 보다 작음"),
      (($s.template.taints // [])[]
        | select(.key == "" or ((.effect as $e | ["NoSchedule", "PreferNoSchedule", "NoExecute"] | index($e)) == null))
        | "taint 의 key 가 비었거나 effect 가 잘못됨: key=\(.key) effect=\(.effect)")
    ][] | "nodepool/\($n): \(.)"')

machines=$(kubectl get machines -o json | jq -r --arg mac "$MAC" --arg bc "$BROADCAST" '
  .items[] | .metadata.name as $n | .spec as $s
  | [
      (select(($s.nodeName // "") == "") | "nodeName 이 비어 있음"),
      (select($s.power.provider == "wol" and $s.power.wol == null) | "power.provider 가 wol 인데 power.wol 이 없음"),
      (select($s.power.wol != null and (($s.power.wol.macAddress // "") | test($mac) | not)) | "macAddress 형식이 맞지 않음"),
      (select(($s.power.wol.broadcastAddress // "") | test($bc) | not) | "broadcastAddress 가 IPv4 주소(:포트)가 아님"),
      (($s.capacity // {}) | to_entries[]
        | select((.value | type == "number" and . < 0) or (.value | type == "string" and startswith("-")))
        | "capacity 에 음수: \(.key)=\(.value)"),
      (select((($s.capacity // {}) | length) > 64) | "capacity 항목이 64 개를 넘음")
    ][] | "machine/\($n): \(.)"')

found=$(printf '%s\n%s\n' "$pools" "$machines" | sed '/^$/d')
if [ -n "$found" ]; then
  echo "새 규칙을 어기는 객체:"
  printf '%s\n' "$found" | sed 's/^/  /'
  exit 1
fi
echo "새 규칙을 어기는 NodePool·Machine 이 없습니다."
