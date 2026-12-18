#!/bin/sh
# 커밋·릴리스 전 점검을 한 번에 — 서식 · vet · 의존성 정리 · 테스트(모듈 경계 포함) · 취약점(govulncheck) · 다른 OS vet · 재현 가능한 빌드.
# 하나라도 실패하면 멈춘다. deploy-server 의 check.sh 와 같은 순서다.
set -eu
echo "== 서식"; test -z "$(gofmt -l cmd internal)" || { gofmt -l cmd internal; echo "gofmt 필요" >&2; exit 1; }
echo "== vet"; go vet ./...
# go.mod·go.sum 이 코드가 실제로 가져오는 것과 같은지(시험 전용 의존성이 indirect 로 남는 등 어긋남을 막는다)
echo "== 의존성 정리 (go mod tidy)"; go mod tidy -diff
# 레이스 검출기는 cgo 가 필요하다. 실행 파일 빌드(build.sh)는 계속 CGO_ENABLED=0 이다
echo "== 테스트 (레이스 검출)"; CGO_ENABLED=1 go test -race -count=1 ./...
echo "== 취약점 (govulncheck)"; GOFLAGS=-mod=mod go run golang.org/x/vuln/cmd/govulncheck@latest ./...
echo "== 다른 운영체제용 vet"
GOOS=linux GOARCH=amd64 go vet ./... && GOOS=linux GOARCH=arm64 go vet ./...
echo "== 재현 가능한 빌드"; ./build.sh check > /dev/null && echo "같은 소스를 두 번 빌드해 sha256 이 모두 같다"
# sh 에는 pipefail 이 없어 `| tail` 로 이으면 tail 의 종료 코드가 남는다. 출력을 받아 두고 실패를 따로 본다
echo "== 하네스 훅 테스트"; hook_out=$(python3 .claude/hooks/test_guard_edit.py 2>&1) || { echo "$hook_out"; exit 1; }; echo "$hook_out" | tail -1
echo "점검 통과 ($(go version))"
