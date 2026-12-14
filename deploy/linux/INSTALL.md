# 리눅스 서버 설치 (실행 파일 + systemd)

폐쇄망 리눅스(amd64) 서버에 llm-gateway 를 설치한다. 서버에 따로 설치할 런타임은 없다. PostgreSQL 은 이미 있다고 가정한다.

## 묶음 내용

| 파일 | 뜻 |
|---|---|
| `llm-gateway` | 실행 파일(linux amd64) |
| `SHA256SUMS` | 실행 파일 체크섬 |
| `llm-gateway.service` | systemd 서비스 |
| `gateway.env.example` | 환경 변수 예시 |

## 1. 반입 확인

```
sha256sum -c SHA256SUMS
```

## 2. DB 준비 (PostgreSQL 관리자로)

```
CREATE USER gateway WITH PASSWORD '…';
CREATE DATABASE llm_gateway OWNER gateway;
```

테이블은 게이트웨이가 처음 기동할 때 만든다.

## 3. 설치 (root)

```
useradd --system --no-create-home --shell /usr/sbin/nologin llm-gateway
install -D -m 755 llm-gateway /opt/llm-gateway/llm-gateway
install -D -m 600 gateway.env.example /etc/llm-gateway/gateway.env
install -m 644 llm-gateway.service /etc/systemd/system/llm-gateway.service
vi /etc/llm-gateway/gateway.env      # 마스터 키·DB 주소를 채운다
systemctl daemon-reload
systemctl enable --now llm-gateway
```

## 4. 확인

```
systemctl status llm-gateway
journalctl -u llm-gateway -f
curl -s localhost:4000/health/readiness     # DB 가 붙으면 200
```

관리 화면은 `http://서버:4000/ui/` 이고, 처음에는 마스터 키로 로그인해 모델(Ollama 주소)·팀·사용자를 만든다.
방화벽에서 4000 포트를 연다(앞단 프록시를 두면 프록시에서만).

## 업데이트·롤백

```
cp /opt/llm-gateway/llm-gateway /opt/llm-gateway/llm-gateway.prev
install -m 755 llm-gateway /opt/llm-gateway/llm-gateway
systemctl restart llm-gateway
```

새 버전이 마이그레이션을 적용한 뒤에는 이전 실행 파일로 되돌려도 스키마는 되돌아가지 않는다. 업데이트 전에 DB 를 백업한다(`pg_dump`).
