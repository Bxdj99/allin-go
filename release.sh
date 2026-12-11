#!/bin/sh
# 打 Release：创建 GitHub Release 并上传「已签名」的模块包。
#
# 用法：ALLIN_SIGNING_KEY=/path/to/key ./release.sh [tag]
#   tag 省略时从 module/module.prop 读版本号（v1.50.0-go → v1.50.0）
#
# 发布纪律（2026-12-10 审查后）：
#   - 上传前校验 ZIP 内 module.prop 版本、AArch64 ELF、必要文件；
#   - 用 Ed25519 私钥给 ZIP 生成同名 .sig，root 消费端验签后才安装；
#   - 先上传临时名资产，成功后再替换旧资产，传输失败不会留下资产空窗；
#   - Release 正文用 JSON 序列化器生成，不再手工拼裸换行。
set -e
cd "$(dirname "$0")"

TOKEN=$(grep -o 'https://[^:]*:[^@]*@github.com' ~/.git-credentials 2>/dev/null | head -1 | sed 's|https://||;s|@github.com||' | cut -d: -f2)
if [ -z "$TOKEN" ]; then
  echo "找不到 GitHub token（~/.git-credentials）" >&2
  exit 1
fi

VER=$(grep '^version=' module/module.prop | cut -d= -f2 | tr -d ' ')
TAG=${1:-$(echo "$VER" | sed 's/-go$//')}
ZIP="AllIn-Go.zip"
ASSET="AllIn-Go-${TAG}.zip"
SIGASSET="$ASSET.sig"
INFOASSET="$ASSET.buildinfo.json"
REPO="Bxdj99/allin-go"
TMP=${TMPDIR:-/tmp}
SIGN_KEY=${ALLIN_SIGNING_KEY:-$PWD/../allin-update-signing.key}
[ -f "$SIGN_KEY" ] || SIGN_KEY="$PWD/allin-update-signing.key"

if [ ! -f "$ZIP" ]; then
  echo "缺少 $ZIP，先跑 ./build.sh" >&2
  exit 1
fi
if [ ! -f "$SIGN_KEY" ]; then
  echo "找不到签名私钥：$SIGN_KEY" >&2
  echo "请用 ALLIN_SIGNING_KEY=/path/to/key 指定；私钥不要提交进仓库。" >&2
  exit 1
fi
if [ -n "$(git status --porcelain 2>/dev/null)" ]; then
  echo "工作树不干净：请先提交，确保 Release 能绑定到明确的提交。" >&2
  exit 1
fi

COMMIT=$(git rev-parse HEAD 2>/dev/null || echo unknown)
echo "==> 版本 $VER  tag $TAG  commit $COMMIT"

# 发布前离线校验：版本/架构/必要文件必须与 tag 对得上。
python3 - "$ZIP" "$VER" "$TAG" <<'PY'
import hashlib, os, sys, zipfile
zpath, ver, tag = sys.argv[1], sys.argv[2], sys.argv[3]
required = ["module.prop","bin/allin","service.sh","action.sh","uninstall.sh",
            "guard.sh","watchdog.sh","boot-completed.sh","update.sh"]
with zipfile.ZipFile(zpath) as z:
    names = set(z.namelist())
    missing = [n for n in required if n not in names]
    if missing:
        sys.exit("ZIP 缺少必要文件: " + ", ".join(missing))
    prop = z.read("module.prop").decode("utf-8", "replace")
    got = ""
    for line in prop.splitlines():
        if line.startswith("version="):
            got = line.split("=",1)[1].strip()
    if got != ver:
        sys.exit("ZIP 内 module.prop 版本 %r 与当前 %r 不一致" % (got, ver))
    hdr = z.read("bin/allin")[:20]
    if len(hdr) < 20 or hdr[:4] != b"\x7fELF" or hdr[4] != 2:
        sys.exit("bin/allin 不是 ELF64")
    machine = int.from_bytes(hdr[18:20], "little")
    if machine != 0xB7:
        sys.exit("bin/allin 不是 AArch64（e_machine=%#x）" % machine)
print("    ZIP 校验通过，sha256=%s" % hashlib.sha256(open(zpath,"rb").read()).hexdigest())
PY

# tag 必须指向当前 HEAD（允许本地尚未打 tag，脚本会创建）。
if git rev-parse -q --verify "refs/tags/$TAG" >/dev/null 2>&1; then
  TAGCOMMIT=$(git rev-list -n 1 "$TAG" 2>/dev/null || echo "")
  if [ "$TAGCOMMIT" != "$COMMIT" ]; then
    echo "tag $TAG 指向 $TAGCOMMIT，不是当前 HEAD $COMMIT" >&2
    exit 1
  fi
else
  git tag -a "$TAG" -m "All In (Go) $TAG" >/dev/null 2>&1 || true
fi
git push -f origin "$TAG" >/dev/null 2>&1 || echo "警告：tag 推送失败，继续尝试建 Release"

# 签名：Ed25519 对 ZIP 原始字节签名。
SIG="$TMP/$SIGASSET"
openssl pkeyutl -sign -inkey "$SIGN_KEY" -rawin -in "$ZIP" -out "$SIG"
ZIPSHA=$(sha256sum "$ZIP" | cut -d' ' -f1)
SIGSHA=$(sha256sum "$SIG" | cut -d' ' -f1)
echo "==> 已签名 sha256=$ZIPSHA"

INFO="$TMP/$INFOASSET"
python3 - "$INFO" "$TAG" "$VER" "$COMMIT" "$ZIPSHA" "$SIGSHA" <<'PY'
import json, sys, time
path, tag, ver, commit, zsha, ssha = sys.argv[1:7]
json.dump({"tag":tag,"version":ver,"commit":commit,
           "zipSha256":zsha,"sigSha256":ssha,
           "signedAt":int(time.time())}, open(path,"w"), ensure_ascii=False, indent=2)
PY

# Release 正文：JSON 序列化，提交说明里的引号/换行都不会把请求体弄坏。
RELJSON="$TMP/rel.json"
python3 - "$RELJSON" "$TAG" <<'PY'
import json, subprocess, sys
path, tag = sys.argv[1], sys.argv[2]
body = subprocess.check_output(["git","log","-5","--pretty=- %s"]).decode("utf-8","replace")
json.dump({"tag_name":tag,"name":"All In (Go) "+tag,"body":body,
           "draft":False,"prerelease":False}, open(path,"w"), ensure_ascii=False)
PY

echo "==> 创建 / 复用 Release"
EXIST=$(curl -s -H "Authorization: token $TOKEN" \
  "https://api.github.com/repos/$REPO/releases/tags/$TAG")
RID=$(echo "$EXIST" | python3 -c "import sys,json;d=json.load(sys.stdin);print(d.get('id') or '')" 2>/dev/null || echo "")

if [ -n "$RID" ]; then
  echo "    Release 已存在，复用 id=$RID"
else
  RESP=$(curl -s -X POST \
    -H "Authorization: token $TOKEN" \
    -H "Accept: application/vnd.github+json" \
    "https://api.github.com/repos/$REPO/releases" \
    --data-binary "@$RELJSON")
  RID=$(echo "$RESP" | python3 -c "import sys,json;d=json.load(sys.stdin);print(d.get('id') or '')" 2>/dev/null || echo "")
  if [ -z "$RID" ]; then
    echo "创建失败：$(echo "$RESP" | head -c 300)" >&2
    exit 1
  fi
  echo "    新建 release id=$RID"
fi

# 先上传临时名资产。任何一步失败都不删除旧资产。
TS=$(date +%s)
upload_asset() {
  src="$1"; name="$2"; label="$3"
  tmpname="$name.upload-$TS"
  out="$TMP/up-$label.json"
  i=1
  while [ $i -le 5 ]; do
    if CODE=$(curl -s -o "$out" -w '%{http_code}' --max-time 600 --limit-rate 300k \
      -X POST \
      -H "Authorization: token $TOKEN" \
      -H "Content-Type: application/octet-stream" \
      --data-binary "@$src" \
      "https://uploads.github.com/repos/$REPO/releases/$RID/assets?name=$tmpname"); then
      :
    else
      CODE=000
    fi
    echo "    $label 第 $i 次：HTTP $CODE"
    [ "$CODE" = "201" ] && break
    sleep 8
    i=$((i+1))
  done
  if [ "$CODE" != "201" ]; then
    echo "$label 上传失败：$(head -c 200 "$out")" >&2
    return 1
  fi
  python3 -c "import sys,json;d=json.load(open(sys.argv[1]));print(d.get('id') or '')" "$out"
}

NEWZIP_ID=$(upload_asset "$ZIP" "$ASSET" "ZIP") || exit 1
NEWSIG_ID=$(upload_asset "$SIG" "$SIGASSET" "SIG") || exit 1
NEWINFO_ID=$(upload_asset "$INFO" "$INFOASSET" "INFO") || exit 1
echo "    临时资产上传完成：$NEWZIP_ID $NEWSIG_ID $NEWINFO_ID"

# 新资产都已就位，才删除同名旧资产。
for AID in $(echo "$EXIST" | python3 -c "
import sys,json
d=json.load(sys.stdin)
want={'$ASSET','$SIGASSET','$INFOASSET'}
for a in (d.get('assets') or []):
    if a.get('name') in want: print(a.get('id'))
" 2>/dev/null); do
  echo "    删除旧资产 $AID"
  curl -s -X DELETE -H "Authorization: token $TOKEN" \
    "https://api.github.com/repos/$REPO/releases/assets/$AID" >/dev/null
done

# 临时名改成正式名。
rename_asset() {
  aid="$1"; name="$2"
  CODE=$(curl -s -o "$TMP/rename.json" -w '%{http_code}' -X PATCH \
    -H "Authorization: token $TOKEN" \
    -H "Accept: application/vnd.github+json" \
    "https://api.github.com/repos/$REPO/releases/assets/$aid" \
    -d "{\"name\":\"$name\"}")
  [ "$CODE" = "200" ] || { echo "重命名资产 $aid → $name 失败：HTTP $CODE" >&2; return 1; }
}
rename_asset "$NEWZIP_ID" "$ASSET" || exit 1
rename_asset "$NEWSIG_ID" "$SIGASSET" || exit 1
rename_asset "$NEWINFO_ID" "$INFOASSET" || exit 1

echo "==> 完成：https://github.com/$REPO/releases/tag/$TAG"
