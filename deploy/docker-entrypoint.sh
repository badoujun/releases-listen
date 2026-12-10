#!/bin/sh
set -eu

# 容器默认以 root 启动，只为让 ./data、./downloads 这类 bind mount 可写；
# 修正属主后立即降权到 PUID:PGID 执行真正的命令。
if [ "$(id -u)" != "0" ]; then
	exec /usr/local/bin/releases-listen "$@"
fi

PUID="${PUID:-1000}"
PGID="${PGID:-1000}"

if ! awk -F: -v gid="$PGID" '$3 == gid { found = 1 } END { exit !found }' /etc/group; then
	addgroup -S -g "$PGID" app
fi
group="$(awk -F: -v gid="$PGID" '$3 == gid { print $1; exit }' /etc/group)"

if ! awk -F: -v uid="$PUID" '$3 == uid { found = 1 } END { exit !found }' /etc/passwd; then
	adduser -S -D -H -h /data -u "$PUID" -G "$group" app
fi

mkdir -p /data /data/Downloads/releases-listen
chown "$PUID:$PGID" /data /data/Downloads /data/Downloads/releases-listen 2>/dev/null || true

exec su-exec "$PUID:$PGID" /usr/local/bin/releases-listen "$@"
