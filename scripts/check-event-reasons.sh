#!/usr/bin/env bash
# README 의 "주요 Event reason" 목록을 코드가 실제로 내는 Event reason 과 대조한다.
# 코드에 있는데 목록에 없거나(빠짐), 목록에 있는데 코드에 없으면(낡음) 1 로 끝난다.
# 목록에 일부러 싣지 않는 reason 은 아래 OMITTED 에 이유와 함께 둔다.
set -euo pipefail
cd "$(dirname "$0")/.."

# Membership: 풀 크기가 바뀔 때마다 나는 정보성 Normal Event 라 Failed 원인 추적에 필요 없다.
OMITTED="Membership"

# 1) reason 상수: `reasonFoo = "Foo"` 와 `const reasonFoo = "Foo"`.
consts=$(grep -rhoE '^[[:space:]]*(const )?reason[A-Za-z]+ += "[A-Za-z]+"' internal --include='*.go' \
  --exclude='*_test.go' | sed -E 's/.*"([A-Za-z]+)"/\1/')
# 2) Recorder.Event(f) 호출에 문자열 리터럴로 직접 쓴 reason (예: "InvalidSelector").
literals=$(grep -rhoE 'Recorder\.Eventf?\([^,]+, [^,]+, "[A-Za-z]+"' internal --include='*.go' \
  --exclude='*_test.go' | sed -E 's/.*"([A-Za-z]+)"$/\1/')
code=$(printf '%s\n%s\n' "$consts" "$literals" | sort -u)

readme=$(grep -E '^주요 Event reason:' README.md | grep -oE '`[A-Za-z]+`' | tr -d '`' | sort -u)

code_listed=$(comm -23 <(printf '%s\n' "$code") <(printf '%s\n' $OMITTED | sort -u))
missing=$(comm -23 <(printf '%s\n' "$code_listed") <(printf '%s\n' "$readme"))
stale=$(comm -13 <(printf '%s\n' "$code") <(printf '%s\n' "$readme"))

echo "코드의 reason $(printf '%s\n' "$code" | wc -l | tr -d ' ')개, README 목록 $(printf '%s\n' "$readme" | wc -l | tr -d ' ')개, 일부러 뺀 것: $OMITTED"
[ -z "$missing" ] || { echo "README 에 없음:"; printf '  %s\n' $missing; }
[ -z "$stale" ] || { echo "코드에 없음(README 에서 지울 것):"; printf '  %s\n' $stale; }
[ -z "$missing$stale" ]
