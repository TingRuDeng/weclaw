#!/usr/bin/env bash
set -euo pipefail

GITEE_REPO="${GITEE_REPO:-jimdeng891/weclaw}"
GITEE_API_BASE="${GITEE_API_BASE:-https://gitee.com/api/v5}"
GITEE_WEB_BASE="${GITEE_WEB_BASE:-https://gitee.com}"
GITEE_CURL_MAX_TIME="${GITEE_CURL_MAX_TIME:-1800}"

usage() {
  cat <<'EOF'
用法:
  scripts/mirror_gitee_release.sh <vX.Y.Z> <asset-dir>

将当前 Git main/tag 和 asset-dir 中已由 GitHub 权威发布流程验证的资产镜像到 Gitee。

环境:
  GITEE_TOKEN             优先使用；CI/Linux 通过外部 Secret 注入
  GITEE_KEYCHAIN_SERVICE  macOS 回退服务名，默认 weclaw-gitee-release
  GITEE_KEYCHAIN_ACCOUNT  macOS 回退账户名，默认当前用户
  GITEE_REPO              可选，默认 jimdeng891/weclaw
EOF
}

fail() {
  printf 'Gitee 镜像失败：%s\n' "$*" >&2
  exit 1
}

sha256_tool() {
  if command -v shasum >/dev/null 2>&1; then
    printf 'shasum\n'
  elif command -v sha256sum >/dev/null 2>&1; then
    printf 'sha256sum\n'
  else
    fail "缺少 SHA-256 校验命令：shasum 或 sha256sum"
  fi
}

sha256_file() {
  local tool
  tool="$(sha256_tool)"
  if [[ "$tool" == "shasum" ]]; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    sha256sum "$1" | awk '{print $1}'
  fi
}

sha256_check_manifest() {
  local dir="$1" tool
  tool="$(sha256_tool)"
  if [[ "$tool" == "shasum" ]]; then
    (cd "$dir" && shasum -a 256 -c checksums.txt)
  else
    (cd "$dir" && sha256sum -c checksums.txt)
  fi
}

load_gitee_token() {
  if [[ -n "${GITEE_TOKEN:-}" ]]; then
    export GITEE_TOKEN
    return
  fi

  [[ "$(uname -s 2>/dev/null)" == "Darwin" ]] || fail "缺少 GITEE_TOKEN"
  command -v security >/dev/null 2>&1 || fail "缺少 GITEE_TOKEN，且系统没有 macOS security 命令"

  local account service token
  account="${GITEE_KEYCHAIN_ACCOUNT:-${USER:-}}"
  service="${GITEE_KEYCHAIN_SERVICE:-weclaw-gitee-release}"
  [[ -n "$account" ]] || fail "无法确定 macOS 钥匙串账户名"
  if ! token="$(security find-generic-password -a "$account" -s "$service" -w)"; then
    fail "缺少 GITEE_TOKEN，且无法读取 macOS 钥匙串服务 $service"
  fi
  [[ -n "$token" ]] || fail "macOS 钥匙串服务 $service 中的 Token 为空"
  GITEE_TOKEN="$token"
  export GITEE_TOKEN
  unset token
  printf '==> 已从 macOS 钥匙串加载 Gitee Token\n'
}

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
  usage
  exit 0
fi
[[ $# -eq 2 ]] || { usage >&2; exit 1; }

TAG="$1"
ASSET_DIR="$2"
[[ "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "tag 必须是 vX.Y.Z"
[[ -d "$ASSET_DIR" ]] || fail "asset-dir 不存在：$ASSET_DIR"
load_gitee_token
[[ "$GITEE_TOKEN" != *$'\n'* && "$GITEE_TOKEN" != *$'\r'* ]] || fail "GITEE_TOKEN 格式无效"
[[ "$GITEE_CURL_MAX_TIME" =~ ^[1-9][0-9]*$ ]] || fail "GITEE_CURL_MAX_TIME 必须是正整数秒"

for command_name in git curl python3 gzip cp gh; do
  command -v "$command_name" >/dev/null 2>&1 || fail "缺少命令：$command_name"
done
sha256_tool >/dev/null

SOURCE_ASSETS=(
  weclaw_darwin_arm64
  weclaw_linux_amd64
)
GITEE_BINARY_ASSETS=(
  weclaw_darwin_arm64
  weclaw_linux_amd64
)
EXPECTED_ASSETS=(checksums.txt)
for asset_name in "${GITEE_BINARY_ASSETS[@]}"; do
  EXPECTED_ASSETS+=("${asset_name}.gz")
done

actual_count="$(find "$ASSET_DIR" -maxdepth 1 -type f | wc -l | tr -d '[:space:]')"
[[ "$actual_count" == "$((${#SOURCE_ASSETS[@]} + 1))" ]] || fail "asset-dir 文件数为 $actual_count，期望 $((${#SOURCE_ASSETS[@]} + 1))"
for asset_name in "${SOURCE_ASSETS[@]}" checksums.txt; do
  [[ -f "$ASSET_DIR/$asset_name" ]] || fail "缺少资产：$asset_name"
done
python3 - "$ASSET_DIR/checksums.txt" "${SOURCE_ASSETS[@]}" <<'PY' || fail "checksums.txt 条目校验失败"
import re
import sys

checksum_path = sys.argv[1]
expected = set(sys.argv[2:])
entries = {}
with open(checksum_path, encoding="utf-8") as handle:
    for lineno, raw in enumerate(handle, 1):
        line = raw.strip()
        if not line:
            continue
        match = re.fullmatch(r"([0-9a-fA-F]{64})\s+\*?(\S+)", line)
        if not match:
            raise SystemExit(f"checksums.txt 第 {lineno} 行格式无效: {line}")
        _, name = match.groups()
        if name in entries:
            raise SystemExit(f"checksums.txt 存在重复条目: {name}")
        entries[name] = True

if set(entries) != expected:
    missing = sorted(expected - set(entries))
    extra = sorted(set(entries) - expected)
    raise SystemExit(f"checksums.txt 条目与期望资产不匹配: missing={missing} extra={extra}")
PY
sha256_check_manifest "$ASSET_DIR" >/dev/null || fail "本地资产摘要校验失败"

umask 077
TEMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/weclaw-gitee-mirror.XXXXXX")"
cleanup() {
  rm -rf "$TEMP_DIR"
}
trap cleanup EXIT
handle_mirror_signal() {
  local exit_code="$1"
  trap - INT TERM
  exit "$exit_code"
}
# 收到 INT/TERM 时以 128+signal 退出，随后由 EXIT cleanup 删除临时目录、认证头文件和 askpass。
trap 'handle_mirror_signal 130' INT
trap 'handle_mirror_signal 143' TERM

MIRROR_DIR="$TEMP_DIR/mirror-assets"
mkdir -p "$MIRROR_DIR"
for asset_name in "${GITEE_BINARY_ASSETS[@]}"; do
  gzip -n -9 -c "$ASSET_DIR/$asset_name" >"$MIRROR_DIR/$asset_name.gz"
done
cp "$ASSET_DIR/checksums.txt" "$MIRROR_DIR/checksums.txt"
local_checksums_sha256="$(sha256_file "$MIRROR_DIR/checksums.txt")"

AUTH_HEADER_FILE="$TEMP_DIR/auth-header"
ASKPASS_FILE="$TEMP_DIR/askpass.sh"
printf 'Authorization: token %s\n' "$GITEE_TOKEN" >"$AUTH_HEADER_FILE"
cat >"$ASKPASS_FILE" <<'EOF'
#!/bin/sh
case "$1" in
  *Username*) printf '%s\n' "${GITEE_USERNAME:?}" ;;
  *Password*) printf '%s\n' "${GITEE_TOKEN:?}" ;;
  *) exit 1 ;;
esac
EOF
chmod 700 "$ASKPASS_FILE"

GITEE_OWNER="${GITEE_REPO%%/*}"
export GITEE_USERNAME="${GITEE_USERNAME:-$GITEE_OWNER}"
export GIT_ASKPASS="$ASKPASS_FILE"
export GIT_TERMINAL_PROMPT=0
CURL_SECURE=(--connect-timeout 30 --max-time "$GITEE_CURL_MAX_TIME" --proto '=https' --tlsv1.2 --header "@${AUTH_HEADER_FILE}")
# 公开资产下载不得携带 Authorization；跟随重定向并要求最终 HTTP 200。
CURL_DOWNLOAD=(-sSL --connect-timeout 30 --max-time "$GITEE_CURL_MAX_TIME" --proto '=https' --tlsv1.2)

download_checksums() {
  local url="$1" dest="$2" status
  if ! status="$(curl "${CURL_DOWNLOAD[@]}" -o "$dest" -w '%{http_code}' "$url")"; then
    printf '回拉 Gitee checksums.txt 失败（curl 退出码非 0）\n' >&2
    return 1
  fi
  if [[ "$status" != "200" ]]; then
    printf '回拉 Gitee checksums.txt 返回 HTTP %s\n' "$status" >&2
    return 1
  fi
  return 0
}

printf '==> 验证 Gitee Token 和目标仓库\n'
repo_json="$TEMP_DIR/repo.json"
repo_probe_status="$(curl -sS "${CURL_SECURE[@]}" --get \
  -o "$repo_json" -w '%{http_code}' \
  "${GITEE_API_BASE}/repos/${GITEE_REPO}")"
[[ "$repo_probe_status" == "200" ]] || fail "验证 Gitee Token 返回 HTTP ${repo_probe_status}"
python3 - "$repo_json" "$GITEE_REPO" <<'PY' || fail "Gitee Token 返回的目标仓库不匹配"
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    repo = json.load(handle)
if not isinstance(repo, dict) or repo.get("full_name") != sys.argv[2]:
    raise SystemExit(1)
PY

printf '==> 同步 main 和 %s 到 Gitee\n' "$TAG"
git rev-parse -q --verify "refs/tags/$TAG" >/dev/null || fail "本地 tag 不存在：$TAG"
gitee_git_url="${GITEE_WEB_BASE}/${GITEE_REPO}.git"
git push "$gitee_git_url" HEAD:refs/heads/main "refs/tags/$TAG:refs/tags/$TAG"
local_head="$(git rev-parse HEAD)"
local_tag="$(git rev-parse "refs/tags/$TAG")"
remote_refs="$(git ls-remote "$gitee_git_url" refs/heads/main "refs/tags/$TAG")"
remote_main="$(awk '$2 == "refs/heads/main" { print $1 }' <<<"$remote_refs")"
remote_tag="$(awk -v ref="refs/tags/$TAG" '$2 == ref { print $1 }' <<<"$remote_refs")"
[[ "$remote_main" == "$local_head" ]] || fail "Gitee main 未同步到当前提交"
[[ "$remote_tag" == "$local_tag" ]] || fail "Gitee tag 未同步到当前 tag"

release_json="$TEMP_DIR/release.json"
probe_status="$(curl -sS "${CURL_SECURE[@]}" --get \
  -o "$release_json" -w '%{http_code}' \
  "${GITEE_API_BASE}/repos/${GITEE_REPO}/releases/tags/${TAG}")"
create_release=false
case "$probe_status" in
  200)
    release_probe_state="$(python3 - "$release_json" "$TAG" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    release = json.load(handle)
if release is None:
    print("missing")
elif isinstance(release, dict) and release.get("tag_name") == sys.argv[2] and release.get("id"):
    print("existing")
else:
    print("invalid")
PY
)" || fail "无法解析 Gitee Release 查询结果"
    case "$release_probe_state" in
      existing)
        printf '==> 复用已有 Gitee Release：%s\n' "$TAG"
        ;;
      missing)
        create_release=true
        ;;
      *)
        fail "Gitee Release 查询结果无效"
        ;;
    esac
    ;;
  404)
    create_release=true
    ;;
  *)
    fail "查询 Gitee Release 返回 HTTP ${probe_status}"
    ;;
esac
if [[ "$create_release" == true ]]; then
  printf '==> 创建 Gitee Release：%s\n' "$TAG"
  curl -fsS "${CURL_SECURE[@]}" \
    --form-string "tag_name=$TAG" \
    --form-string "target_commitish=main" \
    --form-string "name=$TAG" \
    --form-string "body=GitHub 权威 Release $TAG 的校验后镜像。" \
    --form-string "prerelease=false" \
    -o "$release_json" \
    "${GITEE_API_BASE}/repos/${GITEE_REPO}/releases"
fi

release_id="$(python3 - "$release_json" "$TAG" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    release = json.load(handle)
if release.get("tag_name") != sys.argv[2] or not release.get("id"):
    raise SystemExit("Gitee release response tag/id invalid")
print(release["id"])
PY
)" || fail "无法确认 Gitee Release"

# 配额已满时显式启用预清理，仍保护三个完整版本和当前目标。
if [[ "${GITEE_RETENTION_PRE_CLEAN:-false}" == true ]]; then
  python3 "$(dirname "$0")/gitee_retention.py" "$TAG" --auth-header "$AUTH_HEADER_FILE" --apply
fi

attachment_json="$TEMP_DIR/attachments.json"
curl -fsS "${CURL_SECURE[@]}" --get \
  -o "$attachment_json" \
  "${GITEE_API_BASE}/repos/${GITEE_REPO}/releases/${release_id}/attach_files"
python3 - "$attachment_json" "$TEMP_DIR/existing-assets" "$TEMP_DIR/existing-checksums" "$MIRROR_DIR" "${EXPECTED_ASSETS[@]}" <<'PY' || fail "Gitee 既有附件校验失败"
import json
import os
import sys

attachment_path, output_path, checksums_path, mirror_dir, *expected = sys.argv[1:]
expected_set = set(expected)
with open(attachment_path, encoding="utf-8") as handle:
    attachments = json.load(handle)

seen = {}
for attachment in attachments:
    name = attachment.get("name", "")
    if not name:
        continue
    if name in expected_set and name in seen:
        raise SystemExit(f"Gitee 存在重复附件，停止跳过上传: {name}")
    seen[name] = attachment

verified = []
checksums = None
for name in expected:
    if name not in seen:
        continue
    local_size = os.path.getsize(os.path.join(mirror_dir, name))
    remote_size = seen[name].get("size")
    if name == "checksums.txt":
        remote_id = seen[name].get("id")
        remote_url = seen[name].get("browser_download_url")
        if not isinstance(remote_id, int) or remote_id <= 0:
            raise SystemExit("Gitee checksums.txt 附件 ID 无效，无法按 ID 重建")
        if not isinstance(remote_size, int) or remote_size <= 0:
            raise SystemExit("Gitee checksums.txt 附件大小无效，无法按 ID 重建")
        if not isinstance(remote_url, str) or not remote_url.startswith("https://") or any(char.isspace() for char in remote_url):
            raise SystemExit("Gitee checksums.txt 下载地址无效，无法核验摘要")
        # checksums.txt 不按大小跳过；记录身份供回拉摘要与删除前复核。
        checksums = (remote_id, remote_size, remote_url)
        continue
    if not isinstance(remote_size, int) or remote_size != local_size:
        raise SystemExit(
            f"Gitee 已存在附件 {name} 大小不一致: remote={remote_size} local={local_size}"
        )
    verified.append(name)

with open(output_path, "w", encoding="utf-8") as output:
    for name in verified:
        output.write(name + "\n")
with open(checksums_path, "w", encoding="utf-8") as output:
    if checksums is not None:
        output.write("{}\t{}\t{}\n".format(*checksums))
PY

# checksums.txt 已存在时以回拉 SHA-256 为准；仅摘要一致才跳过，否则按 ID 删除旧附件后重建。
skip_assets="$TEMP_DIR/skip-assets"
: >"$skip_assets"
for asset_name in "${GITEE_BINARY_ASSETS[@]}"; do
  if grep -Fxq "${asset_name}.gz" "$TEMP_DIR/existing-assets"; then
    printf '%s\n' "${asset_name}.gz" >>"$skip_assets"
  fi
done
if [[ -s "$TEMP_DIR/existing-checksums" ]]; then
  IFS=$'\t' read -r checksums_attachment_id checksums_attachment_size checksums_download_url <"$TEMP_DIR/existing-checksums"
  remote_checksums="$TEMP_DIR/remote-checksums.txt"
  if ! download_checksums "$checksums_download_url" "$remote_checksums"; then
    fail "回拉 Gitee checksums.txt 失败，保留远端附件"
  fi
  remote_checksums_sha256="$(sha256_file "$remote_checksums")"
  if [[ "$remote_checksums_sha256" == "$local_checksums_sha256" ]]; then
    printf 'checksums.txt\n' >>"$skip_assets"
  fi
  if ! grep -Fxq "checksums.txt" "$skip_assets"; then
    printf '==> checksums.txt 远端摘要不一致，按 ID 删除旧附件后重新上传\n' >&2
    curl -fsS "${CURL_SECURE[@]}" --get \
      -o "$TEMP_DIR/checksums-recheck.json" \
      "${GITEE_API_BASE}/repos/${GITEE_REPO}/releases/${release_id}/attach_files"
    python3 - "$TEMP_DIR/checksums-recheck.json" "$checksums_attachment_id" "$checksums_attachment_size" <<'PY' || fail "checksums.txt 旧附件身份复核失败"
import json
import sys

path, expected_id, expected_size = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
with open(path, encoding="utf-8") as handle:
    attachments = json.load(handle)
matches = [item for item in attachments if item.get("id") == expected_id]
if len(matches) != 1 or matches[0].get("name") != "checksums.txt" or matches[0].get("size") != expected_size:
    raise SystemExit("checksums.txt 旧附件 ID/名称/大小与盘点不一致")
PY
    curl -fsS "${CURL_SECURE[@]}" --request DELETE \
      -o "$TEMP_DIR/checksums-delete.json" \
      "${GITEE_API_BASE}/repos/${GITEE_REPO}/releases/${release_id}/attach_files/${checksums_attachment_id}"
  fi
fi

for asset_name in "${EXPECTED_ASSETS[@]}"; do
  if grep -Fxq "$asset_name" "$skip_assets"; then
    printf '==> 已存在 Gitee 资产，跳过上传：%s\n' "$asset_name"
    continue
  fi
  printf '==> 上传 Gitee 资产：%s\n' "$asset_name"
  upload_exit=0
  upload_metrics="$(curl -sS "${CURL_SECURE[@]}" \
    --form "file=@${MIRROR_DIR}/${asset_name}" \
    --dump-header "$TEMP_DIR/upload-headers" \
    --write-out 'http=%{http_code} uploaded=%{size_upload} seconds=%{time_total}' \
    -o "$TEMP_DIR/upload-${asset_name}.json" \
    "${GITEE_API_BASE}/repos/${GITEE_REPO}/releases/${release_id}/attach_files")" || upload_exit=$?
  printf '上传结果：%s curl_exit=%s %s\n' "$asset_name" "$upload_exit" "$upload_metrics"
  if [[ "$upload_exit" -ne 0 || "$upload_metrics" != http=2[0-9][0-9]\ * ]]; then
    python3 - "$TEMP_DIR/upload-${asset_name}.json" "$TEMP_DIR/upload-headers" <<'PY'
import json
import os
import re
import sys
from pathlib import Path

def safe(value):
    text = str(value)
    token = os.environ.get("GITEE_TOKEN", "")
    if token:
        text = text.replace(token, "[REDACTED]")
    text = re.sub(r"(?i)((?:access_token|token|authorization|password|secret)\s*[=:]\s*)[^\s,;&]+", r"\1[REDACTED]", text)
    return re.sub(r"[\x00-\x1f\x7f]", " ", text)[:2000]

body = Path(sys.argv[1])
if body.exists():
    text = body.read_bytes()[:16384].decode("utf-8", errors="replace")
    try:
        data = json.loads(text)
    except ValueError:
        print("错误正文（非 JSON）：", safe(text))
    else:
        if isinstance(data, dict):
            for key in ("message", "error", "error_description", "errors"):
                if key in data:
                    print(key + ":", safe(data[key]))
        else:
            print("错误正文：", safe(data))
headers = Path(sys.argv[2])
if headers.exists():
    for line in headers.read_text(errors="replace").splitlines():
        if line.lower().startswith(("x-request-id:", "x-correlation-id:", "x-trace-id:", "server:", "retry-after:")):
            print(safe(line))
PY
    fail "上传 ${asset_name} 失败，详见上方脱敏响应"
  fi
done

printf '==> 核对 Gitee Release 资产清单\n'
curl -fsS "${CURL_SECURE[@]}" --get \
  -o "$attachment_json" \
  "${GITEE_API_BASE}/repos/${GITEE_REPO}/releases/${release_id}/attach_files"

python3 - "$attachment_json" "$TEMP_DIR/assets.txt" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    assets = json.load(handle)
seen = set()
with open(sys.argv[2], "w", encoding="utf-8") as output:
    for asset in assets:
        name = asset.get("name", "")
        if not name or name in seen or any(char in name for char in "\t\r\n"):
            raise SystemExit("Gitee release contains invalid or duplicate asset name")
        seen.add(name)
        output.write(name + "\n")
PY

asset_count="$(wc -l <"$TEMP_DIR/assets.txt" | tr -d '[:space:]')"
[[ "$asset_count" == "${#EXPECTED_ASSETS[@]}" ]] || fail "Gitee Release 资产数为 ${asset_count}，期望 ${#EXPECTED_ASSETS[@]}"
for asset_name in "${EXPECTED_ASSETS[@]}"; do
  grep -Fxq "$asset_name" "$TEMP_DIR/assets.txt" || fail "Gitee Release 缺少资产：$asset_name"
done

# 终验阶段重新回拉 checksums.txt，确认远端内容与本次上传的本地摘要一致。
checksums_download_url="$(python3 - "$attachment_json" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    assets = json.load(handle)
matches = [item for item in assets if item.get("name") == "checksums.txt"]
if len(matches) != 1:
    raise SystemExit("checksums.txt 附件数量异常")
url = matches[0].get("browser_download_url")
if not isinstance(url, str) or not url.startswith("https://") or any(char.isspace() for char in url):
    raise SystemExit("checksums.txt 下载地址无效")
print(url)
PY
)" || fail "无法确认 Gitee checksums.txt 下载地址"
download_checksums "$checksums_download_url" "$TEMP_DIR/final-checksums.txt" || fail "回拉 Gitee checksums.txt 失败，保留远端附件"
remote_checksums_sha256="$(sha256_file "$TEMP_DIR/final-checksums.txt")"
[[ "$remote_checksums_sha256" == "$local_checksums_sha256" ]] || fail "Gitee checksums.txt SHA-256 与本地不一致"

python3 "$(dirname "$0")/gitee_retention.py" "$TAG" --auth-header "$AUTH_HEADER_FILE" --apply

printf 'Gitee 镜像完成：%s\n' "$TAG"
