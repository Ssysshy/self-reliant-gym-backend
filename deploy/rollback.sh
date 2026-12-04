#!/usr/bin/env bash
# 一键回滚到上一版：取上一版发布记录里的镜像包，传上去 load，再重启服务。
#
#   ./deploy/rollback.sh user@1.2.3.4              # 回滚到上一版（先确认再执行）
#   ./deploy/rollback.sh user@1.2.3.4 --list       # 先看发布历史，再决定回哪一版
#   ./deploy/rollback.sh user@1.2.3.4 --to 202611241821
#   ./deploy/rollback.sh user@1.2.3.4 --yes        # 不问，直接回（线上已经挂了的时候用）
#   ./deploy/rollback.sh user@1.2.3.4 --dry-run    # 只打印会做什么，不碰服务器
#
# 只回滚容器镜像，这三样故意不动：
# - 数据库。migrations/*.sql 全是建表、加列，没有 DROP/RENAME/TRUNCATE，所以旧版本
#   读新库能正常跑（新加的表和列它不读）。真要退数据只能用 deploy/backup.sh 的备份，
#   那是另一件事，脚本不替你做决定。
# - compose 与 .env。线上配置不属于镜像快照，回滚时保持现状。如果是配置改坏了，
#   回滚镜像救不了，得手工改回来。
# - HTTPS 叠加配置。按服务器上文件在不在自动沿用，和 publish.sh 同一套判断，
#   否则一次回滚就会把 80/443 和证书挂载悄悄弄丢。
#
# 版本从哪来：publish.sh 每发完一次就往服务器 deploy/releases.log 追加一行
# （时间 <TAB> 镜像包 <TAB> git 版本 <TAB> 镜像名=ID ...）。当前在跑哪一版是现场问
# docker 的镜像 ID 得出的，不是看「日志最后一行」——所以连着回滚两次会一路往更早走，
# 而不会在同两版之间来回横跳。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
COMPOSE="deploy/docker-compose.yml"
REMOTE_PATH="/opt/gym"
LEDGER="deploy/releases.log"
REMOTE=""
TO=""
ASSUME_YES=0
DRY_RUN=0
ONLY_LIST=0

usage() {
  cat <<'EOF'
用法: ./deploy/rollback.sh <user@host> [选项]

选项:
  --path <dir>   服务器上的仓库目录，默认 /opt/gym
  --list         只列发布历史，不执行
  --to <版本>    回到指定版本：时间戳（202612011502）或镜像包名
  --yes          跳过确认直接回滚
  --dry-run      只打印将要做什么，不改服务器
  -h, --help     显示帮助

不带 --to 时自动取「当前版本的前一版」。
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --path)    [ -n "${2:-}" ] || { echo "--path 缺少参数"; exit 1; }; REMOTE_PATH="$2"; shift 2 ;;
    --to)      [ -n "${2:-}" ] || { echo "--to 缺少参数"; exit 1; }; TO="$2"; shift 2 ;;
    --yes)     ASSUME_YES=1; shift ;;
    --dry-run) DRY_RUN=1; shift ;;
    --list)    ONLY_LIST=1; shift ;;
    -h|--help) usage; exit 0 ;;
    -*)        echo "未知参数: $1"; usage; exit 1 ;;
    *)         REMOTE="$1"; shift ;;
  esac
done

[ -n "$REMOTE" ] || { usage; exit 1; }

# 目标目录必须是绝对路径，否则 ssh 里 cd 会相对到登录用户的 home
case "$REMOTE_PATH" in
  /*) ;;
  *) echo "--path 必须写成绝对路径，例如 /opt/gym"; exit 1 ;;
esac

echo "==> 检查到 $REMOTE 的连通性"
ssh -o ConnectTimeout=8 "$REMOTE" 'command -v docker >/dev/null' \
  || { echo "连不上 ${REMOTE}，或对方没装 docker"; exit 1; }

if ! ssh "$REMOTE" "test -f '$REMOTE_PATH/$COMPOSE' && test -f '$REMOTE_PATH/.env'"; then
  echo "$REMOTE_PATH 下缺 $COMPOSE 或 .env，这台机器不像部署过"
  exit 1
fi

# 和 publish.sh 一样按文件是否存在追加叠加文件：只跑基础 compose 会重建 web 容器，
# 把 80/443 和证书挂载一起丢掉，「回滚完 https 没了」就是这么来的
COMPOSE_ARGS="-f $COMPOSE"
if ssh "$REMOTE" "test -f '$REMOTE_PATH/deploy/docker-compose.https.yml'"; then
  COMPOSE_ARGS="$COMPOSE_ARGS -f deploy/docker-compose.https.yml"
fi

# 镜像名从 compose 推导，避免在第三个脚本里再抄一份「名字必须对齐」的约定
remote_images() {
  ssh "$REMOTE" "cd '$REMOTE_PATH' && docker compose --env-file .env $COMPOSE_ARGS config --images 2>/dev/null | sort -u" || true
}

# 输出「镜像名=ID 镜像名=ID 」，顺序由镜像名排序决定，两边取出来可直接比字符串
remote_state() {
  local img id out=""
  for img in $(remote_images); do
    id="$(ssh "$REMOTE" "docker image inspect --format '{{.ID}}' '$img' 2>/dev/null" || true)"
    out="${out}${img}=${id} "
  done
  printf '%s' "$out"
}

norm() { printf '%s' "${1:-}" | tr -s '[:space:]' ' ' | sed 's/^ //; s/ $//'; }

# 202612011502 → 2026-12-01 15:02；不认识的格式原样返回
fmt_time() {
  printf '%s' "$1" | sed -E \
    -e 's/^([0-9]{4})([0-9]{2})([0-9]{2})([0-9]{2})([0-9]{2})([0-9]{2})$/\1-\2-\3 \4:\5:\6/' \
    -e 's/^([0-9]{4})([0-9]{2})([0-9]{2})([0-9]{2})([0-9]{2})$/\1-\2-\3 \4:\5/'
}

# 一条记录拆成一行 TSV 存着，用 sed + cut 取字段。
# 不用 bash 数组：macOS 自带的是 3.2，空数组展开在 set -u 下会报 unbound variable。
field() { printf '%s\n' "$ENTRIES" | sed -n "${1}p" | cut -f"${2}"; }
entry_count() { printf '%s' "$ENTRIES" | grep -c '' || true; }

LEDGER_TEXT="$(ssh "$REMOTE" "cat '$REMOTE_PATH/$LEDGER' 2>/dev/null" || true)"
ENTRIES=""
FALLBACK=0

if [ -n "$(printf '%s' "$LEDGER_TEXT" | tr -d '[:space:]')" ]; then
  ENTRIES="$(printf '%s\n' "$LEDGER_TEXT" | grep -E '^[0-9]{12,14}' || true)"
else
  # 记录机制是后加的，老部署上还没有 releases.log。退化成按本机 base/ 里的归档推测：
  # 归档是构建时按时间命名的，最新的那份通常就是当前线上跑的。够用，但要说清楚是猜的。
  FALLBACK=1
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    b="$(basename "$f")"
    s="$(printf '%s' "$b" | sed -n 's/^gym-images-\([0-9][0-9]*\)\.tar$/\1/p')"
    ENTRIES="${ENTRIES}${s}"$'\t'"${b}"$'\t'"?"$'\t'"?"$'\n'
  done <<EOF
$(ls -t "$ROOT"/base/gym-images-*.tar 2>/dev/null || true)
EOF
fi

N="$(entry_count)"
[ "$N" -ge 1 ] || {
  echo "没找到任何版本记录：$REMOTE_PATH/$LEDGER 为空，本机 $ROOT/base/ 里也没有镜像包"
  echo "先发一次 ./deploy/publish.sh ${REMOTE}，之后才会有历史"
  exit 1
}

# 当前跑的是哪一版：拿线上实际镜像 ID 去记录里找，取最后一条匹配（重复发布时以最新为准）
CUR_STATE="$(norm "$(remote_state)")"
CUR_IDX=0
K=1
while [ "$K" -le "$N" ]; do
  if [ -n "$CUR_STATE" ] && [ "$(norm "$(field "$K" 4)")" = "$CUR_STATE" ]; then
    CUR_IDX="$K"
  fi
  K=$((K + 1))
done

if [ "$ONLY_LIST" -eq 1 ]; then
  echo
  echo "==> $REMOTE:$REMOTE_PATH 的发布记录（新 → 旧）"
  K="$N"
  while [ "$K" -ge 1 ]; do
    MARK=""
    if [ "$K" = "$CUR_IDX" ]; then MARK="   ← 当前"; fi
    printf '   %2s. %s  %-9s %s%s\n' "$K" "$(fmt_time "$(field "$K" 1)")" "$(field "$K" 3)" "$(field "$K" 2)" "$MARK"
    K=$((K - 1))
  done
  echo
  if [ "$FALLBACK" -eq 1 ]; then
    echo "注意：服务器上还没有 ${LEDGER}，这份列表是按本机 base/ 的镜像包推测的，"
    echo "      按「最新一份 = 当前线上」假设，所以不带参数时会回滚到第 2 条。"
  elif [ "$CUR_IDX" -gt 1 ]; then
    echo "上一版是第 $((CUR_IDX - 1)) 条；不带参数执行就是回滚到它。"
  fi
  exit 0
fi

# ---- 选目标版本 ----
if [ -n "$TO" ]; then
  T=0
  K=1
  while [ "$K" -le "$N" ]; do
    S="$(field "$K" 1)"
    if [ "$S" = "$TO" ] || [ "${S#"$TO"}" != "$S" ] || [ "$(field "$K" 2)" = "$TO" ]; then
      T="$K"
    fi
    K=$((K + 1))
  done
  if [ "$T" -eq 0 ]; then
    # 记录里没有，但本机归档还在：允许按归档名点名，这种明确指定的操作不该被记录挡死。
    # --to 接受三种写法：时间戳（202611241821）、归档名、归档名的一部分
    MATCH=""
    case "$TO" in
      gym-images-*.tar) if [ -f "$ROOT/base/$TO" ]; then MATCH="$TO"; fi ;;
    esac
    if [ -z "$MATCH" ]; then
      MATCH="$({ ls -t "$ROOT"/base/gym-images-*"${TO}"*.tar 2>/dev/null || true; } | head -1 | sed 's|.*/||')"
    fi
    if [ -n "$MATCH" ]; then
      # 时间那一列统一用归档名里的时间戳，免得传完整文件名时显示成一长串
      PSEUDO_STAMP="$(printf '%s' "$MATCH" | sed -n 's/^gym-images-\([0-9][0-9]*\)\.tar$/\1/p')"
      [ -n "$PSEUDO_STAMP" ] || PSEUDO_STAMP="$TO"
      # 注意别用 ENTRIES="${ENTRIES}..." 直接拼：命令替换会吃掉结尾换行，
      # 直接拼会把新记录接到上一行尾巴上，字段就全错位了
      ENTRIES="$(printf '%s\n%s' "$ENTRIES" "$(printf '%s\t%s\t?\t?' "$PSEUDO_STAMP" "$MATCH")")"
      N=$((N + 1))
      T="$N"
      echo "    $MATCH 不在版本记录里，按本机归档处理（无法校验镜像 ID）"
    else
      echo "记录里没有匹配 --to ${TO} 的版本，本机 base/ 里也没有对应的归档"
      echo "先 --list 看有哪些可选值"
      exit 1
    fi
  fi
elif [ "$FALLBACK" -eq 1 ]; then
  if [ "$N" -lt 2 ]; then
    echo "本机 base/ 里只有一份镜像包，没有更早的可回"
    exit 1
  fi
  T=2
  echo "    注意：服务器上没有版本记录，按 base/ 的归档推测——最新一份当当前版本，取上一份"
elif [ "$CUR_IDX" -eq 0 ]; then
  echo "线上正在跑的镜像不在版本记录里（记录机制上线前发的，或镜像被手工换过）。"
  echo "先跑 ./deploy/rollback.sh $REMOTE --list 看历史，再用 --to 指定要回到哪一版。"
  exit 1
elif [ "$CUR_IDX" -eq 1 ]; then
  echo "当前跑的就是记录里最早的那一版，记录中没有更早的了"
  # 记录刚开始记时只有一条，但 base/ 里通常还躺着更早的归档。不自动猜，只把可选项摆出来
  HINT=""
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    b="$(basename "$f")"
    if [ "$b" != "$(field 1 2)" ]; then
      HINT="${HINT}    ./deploy/rollback.sh ${REMOTE} --to $(printf '%s' "$b" | sed 's/^gym-images-//; s/\.tar$//')"$'\n'
    fi
  done <<EOF
$(ls -t "$ROOT"/base/gym-images-*.tar 2>/dev/null | head -4 || true)
EOF
  if [ -n "$HINT" ]; then
    echo "本机 base/ 里还有更早的归档，想要哪一份就点名（脚本不会替你猜）："
    printf '%s' "$HINT" | head -3
  fi
  exit 1
else
  T=$((CUR_IDX - 1))
fi

T_STAMP="$(field "$T" 1)"
T_TAR="$(field "$T" 2)"
T_REV="$(field "$T" 3)"
T_STATE="$(norm "$(field "$T" 4)")"

# 记录里可能是 "?"（老归档推测来的）或 "unknown"（发版时没取到镜像 ID），
# 只有真正带 "名字=ID" 的记录才能用来校验，否则会把 unknown 当成要匹配的目标
HAS_IDS=0
if printf '%s' "$T_STATE" | grep -q '='; then HAS_IDS=1; fi

if [ -n "$CUR_STATE" ] && [ "$HAS_IDS" -eq 1 ] && [ "$T_STATE" = "$CUR_STATE" ]; then
  echo "目标版本和线上正在跑的镜像完全一致，不需要回滚"
  exit 1
fi

# ---- 镜像从哪来：优先用服务器上还留着的镜像，其次本机归档，最后服务器归档 ----
MODE=""
LOCAL_TAR="$ROOT/base/$T_TAR"
REMOTE_TAR="$REMOTE_PATH/deploy/releases/$T_TAR"

if [ "$HAS_IDS" -eq 1 ]; then
  # 之前 load 过的镜像 tag 会被新版本顶掉，但镜像本身还在，能直接重新打 tag —— 省一次 42MB
  HAVE_ALL=1
  for pair in $T_STATE; do
    if [ "${pair#*=}" = "${pair%%=*}" ] || [ -z "${pair#*=}" ]; then
      HAVE_ALL=0
      break
    fi
    if ! ssh "$REMOTE" "docker image inspect '${pair#*=}' >/dev/null 2>&1"; then
      HAVE_ALL=0
      break
    fi
  done
  if [ "$HAVE_ALL" -eq 1 ]; then MODE="retag"; fi
fi

if [ -z "$MODE" ] && [ -f "$LOCAL_TAR" ]; then MODE="local"; fi
if [ -z "$MODE" ] && ssh "$REMOTE" "test -f '$REMOTE_TAR'"; then MODE="remote"; fi

if [ -z "$MODE" ]; then
  echo
  echo "找不到 $T_STAMP 这一版的镜像："
  echo "  - 服务器上已经没有了（docker image prune 会清掉不带 tag 的旧镜像）"
  echo "  - 本机 $LOCAL_TAR 不存在（build.sh 只保留最近 10 个归档）"
  echo "  - 服务器 $REMOTE_TAR 也没有（publish.sh 不会往那儿放）"
  echo
  echo "找一台还留着这个 tar 的机器，放到 $ROOT/base/ 下再执行。"
  exit 1
fi

# ---- 确认 ----
if [ "$FALLBACK" -eq 1 ]; then
  CUR_DESC="推测为 $(fmt_time "$(field 1 1)")（没有版本记录，按 base/ 里最新归档算）"
elif [ "$CUR_IDX" -gt 0 ]; then
  CUR_DESC="$(fmt_time "$(field "$CUR_IDX" 1)")  $(field "$CUR_IDX" 3)"
else
  CUR_DESC="不明（不在版本记录里）"
fi

case "$MODE" in
  retag)  HOW="服务器上还留着这套镜像，只切 tag，不传文件" ;;
  local)  HOW="上传本机 base/${T_TAR}（约 42MB）" ;;
  remote) HOW="直接用服务器上的 deploy/releases/$T_TAR" ;;
esac

echo
echo "即将回滚："
echo "  当前    $CUR_DESC"
echo "  目标    $(fmt_time "$T_STAMP")  $T_REV  $T_TAR"
echo "  方式    $HOW"
echo "  不动    compose、.env、数据库、证书"
echo "  影响    服务会重启，期间约 3-5 秒不可用"
echo

if [ "$DRY_RUN" -eq 1 ]; then
  echo "--dry-run：到此为止，没有对服务器做任何改动"
  exit 0
fi

if [ "$ASSUME_YES" -ne 1 ]; then
  printf '继续？[y/N] '
  read -r ANS || ANS=""
  case "${ANS:-}" in
    y|Y|yes|YES) ;;
    *) echo "已取消"; exit 1 ;;
  esac
fi

# ---- 执行 ----
case "$MODE" in
  retag)
    echo "==> 把镜像重新打回 tag"
    TAG_CMD=""
    for pair in $T_STATE; do
      TAG_CMD="$TAG_CMD docker image tag '${pair#*=}' '${pair%%=*}' &&"
    done
    ssh "$REMOTE" "${TAG_CMD% &&}"
    ;;
  local)
    echo "==> 上传镜像包"
    scp "$LOCAL_TAR" "$REMOTE:/tmp/gym-rollback.tar"
    echo "==> 服务器加载镜像"
    ssh "$REMOTE" "docker load -i /tmp/gym-rollback.tar && rm -f /tmp/gym-rollback.tar"
    ;;
  remote)
    echo "==> 服务器加载镜像"
    ssh "$REMOTE" "docker load -i '$REMOTE_TAR'"
    ;;
esac

# 校验：加载完的镜像 ID 必须和目标记录一模一样。对不上就停在这里，
# 宁可不重启——带着错误的镜像起来，比现在这一版更糟。
if [ "$HAS_IDS" -eq 1 ]; then
  echo "==> 校验镜像 ID"
  NOW_STATE="$(norm "$(remote_state)")"
  if [ "$NOW_STATE" != "$T_STATE" ]; then
    echo "    对不上，已停在重启前："
    echo "      目标 $T_STATE"
    echo "      实际 $NOW_STATE"
    exit 1
  fi
  echo "    一致"
fi

echo "==> 重启服务"
# --force-recreate：镜像 ID 变了也强制重建容器，不依赖 compose 自己的「是否最新」判断
ssh "$REMOTE" "set -e; cd '$REMOTE_PATH' && docker compose --env-file .env $COMPOSE_ARGS up -d --force-recreate --remove-orphans"

echo "==> 冒烟检查（127.0.0.1:18080 首页）"
CODE=""
TRIES=0
while [ "$TRIES" -lt 15 ]; do
  CODE="$(ssh "$REMOTE" "curl -s -o /dev/null -m 3 -w '%{http_code}' http://127.0.0.1:18080/ 2>/dev/null" || true)"
  if [ "$CODE" = "200" ]; then break; fi
  TRIES=$((TRIES + 1))
  sleep 1
done

echo
ssh "$REMOTE" "cd '$REMOTE_PATH' && docker compose --env-file .env $COMPOSE_ARGS ps"
echo
ssh "$REMOTE" "docker stats --no-stream --format '{{.Name}}: {{.MemUsage}}'"

echo
if [ "$CODE" = "200" ]; then
  echo "回滚完成，已经回到 $(fmt_time "$T_STAMP") 那一版，首页返回 200。"
else
  echo "镜像已切换，但首页返回 ${CODE:-无响应}——服务没起来，先看日志："
  echo "  ssh $REMOTE \"cd $REMOTE_PATH && docker compose --env-file .env $COMPOSE_ARGS logs -n 100 api\""
fi

echo
if [ "$CUR_IDX" -gt 0 ]; then
  echo "要退回这次回滚（回到 $(fmt_time "$(field "$CUR_IDX" 1)")）："
  echo "  ./deploy/rollback.sh $REMOTE --to $(field "$CUR_IDX" 1)"
else
  echo "要退回这次回滚，用 --list 看刚才那一版的时间戳，再 --to 指定。"
fi
echo "旧镜像仍留在服务器上（每份约 42MB），确认没问题后可清理："
echo "  ssh $REMOTE 'docker image prune -f'"
