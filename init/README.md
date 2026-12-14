# 모델 출처 인증 초기화

AI-App 이 모델 출처에 로그인할 때 쓰는 계정을 OpenBao 에 넣는 스크립트다. 지금 쓰는 계정은 Docker Hub 하나이고, 카탈로그 수집이 Docker Model Runner 모델 목록을 읽을 때 쓴다.

Docker Hub 는 로그인하지 않은 요청에 저장소를 앞 100개까지만 보여 준다. 계정을 넣어 두면 수집이 로그인해서 `ai` 네임스페이스의 저장소를 전부 읽는다(`AIAPP_CATALOG_SYNC_LIMIT` 과 상관없다). 계정이 없어도 AI-App 은 그대로 돌고, 수집은 로그인 없이 100개까지 읽는다.

방식은 CB-Tumblebug 의 `init/` 과 같다. 계정을 적은 파일을 암호화해 홈 폴더에 두고, 호스트에서 메모리에 풀어 OpenBao 에 넣는다. AI-App 컨테이너는 OpenBao 에서 읽기만 한다. 스크립트는 CB-Tumblebug(Apache-2.0)의 `init/` 스크립트를 고친 것이다.

## 처음 한 번

`docker compose up -d` 로 `aiapp-openbao` 가 떠 있어야 한다. 스크립트는 `python3`, `openssl`, `curl` 을 쓰고, 등록 스크립트는 `uv` 로 돈다.

| 순서 | 명령 | 하는 일 |
|---|---|---|
| 1 | `./init/genCredential.sh` | 틀을 `~/.aiapp/credentials.yaml` 로 복사한다. 그 파일에 Docker Hub 계정 이름과 토큰을 적는다 |
| 2 | `./init/encCredential.sh` | `~/.aiapp/credentials.yaml.enc` 로 암호화하고 평문 파일을 지운다. 키는 직접 넣거나, 비워 두면 만들어서 `~/.aiapp/.tmp_enc_key` 에 저장한다 |
| 3 | `./init/openbao/openbao-init.sh` | OpenBao 를 초기화하고 봉인을 푼다. AI-App 용 읽기 전용 토큰을 만들어 `.env` 의 `VAULT_TOKEN` 에 적는다 |
| 4 | `./init/openbao/openbao-register-creds.sh` | 암호화한 파일을 메모리에 풀어 OpenBao 의 `secret/aiapp/dockerhub` 에 넣는다 |
| 5 | `docker compose up -d ai-app-server` | 새 `VAULT_TOKEN` 으로 AI-App 을 다시 띄운다 |

Docker Hub 토큰은 공개 저장소 읽기 권한(Public Repo Read-only)이면 된다.

## 그 뒤

| 때 | 명령 |
|---|---|
| `aiapp-openbao` 컨테이너가 다시 뜬 뒤 | `./init/openbao/openbao-unseal.sh`. OpenBao 는 다시 뜨면 봉인된다 |
| 계정을 바꿀 때 | `./init/decCredential.sh` → 파일 수정 → 2, 4 |
| 토큰이 끝나기 전 (수명 768시간) | `./init/openbao/openbao-init.sh` 를 다시 돌리면 새 토큰을 `.env` 에 적는다. 그 뒤 5 |

## 계정을 읽지 못할 때

수집은 멈추지 않고 로그인 없이 100개까지 읽는다. 이유는 `ai-app-server` 로그에 남는다.

| 로그 | 뜻 |
|---|---|
| `VAULT_TOKEN is not set` | `.env` 에 토큰이 없다. 3 을 한다 |
| `Could not read the Docker Hub credentials` + `OpenBao is sealed` | 봉인돼 있다. `openbao-unseal.sh` |
| `Could not read the Docker Hub credentials` + `no secret at the path` | 계정을 넣지 않았다. 4 를 한다 |
| `Could not read the Docker Hub credentials` + `OpenBao refused the token` | 토큰이 끝났다. 3 을 다시 한다 |
| `Docker Hub login failed` | Docker Hub 가 계정 이름이나 토큰을 받지 않았다 |

## 파일이 놓이는 곳

| 파일 | 내용 |
|---|---|
| `~/.aiapp/credentials.yaml.enc` | 암호화한 계정 파일 |
| `~/.aiapp/.tmp_enc_key` | 푸는 키 (만들어 저장하게 했을 때) |
| `~/.aiapp/openbao-init.json` | OpenBao 봉인 해제 키와 루트 토큰. 잃으면 OpenBao 를 지우고 다시 만들어야 한다 |
| `.env` 의 `VAULT_TOKEN` | AI-App 이 쓰는 읽기 전용 토큰. `secret/aiapp/*` 읽기만 된다 |
| `./container-volume/openbao-data` | OpenBao 데이터 |

`~/.aiapp` 은 컨테이너에 붙이지 않는다. 폴더는 700, 파일은 600 으로 만든다.

## 환경 변수

| 변수 | 기본값 | 내용 |
|---|---|---|
| `AIAPP_CRED_PATH` | `~/.aiapp` | 계정 파일과 초기화 결과를 두는 폴더 |
| `AIAPP_CRED_KEY` | | 푸는 키. 키 파일이 없을 때 쓴다. 둘 다 없으면 물어본다 |
| `VAULT_ADDR` | `http://localhost:8201` | 스크립트가 OpenBao 에 닿는 주소. `AIAPP_OPENBAO_PORT` 를 바꿨으면 맞춘다 |
| `VAULT_WRITE_TOKEN` | `openbao-init.json` 의 루트 토큰 | 등록할 때 쓰는 토큰 |

OpenBao 포트는 이 호스트의 루프백 주소에만 연다(TLS 를 쓰지 않는다). 같은 호스트의 CB-Tumblebug 이 8200 을 쓰므로 기본값은 8201 이다.
