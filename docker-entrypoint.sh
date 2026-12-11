#!/bin/sh
set -eu

# 官方镜像以 root 启动，仅用于修正数据卷属主，随后立刻降权到 appuser。
# Linux 上 docker compose 的 bind mount（./data）若不存在会由 Docker 以
# root:root 创建，容器内的 appuser 无法写入，旧镜像会因此启动失败。
# 容器的 CMD / compose command 只传运行参数（如 "-web-dir"），而 su-exec
# 要求第一个参数是可执行文件，因此参数以 "-" 开头时补上服务端二进制。
if [ "$#" -gt 0 ] && [ "${1#-}" != "$1" ]; then
	set -- /app/reminder "$@"
fi

if [ "$(id -u)" = "0" ]; then
	data_dir="${DATA_DIR:-/app/data}"
	mkdir -p "$data_dir"
	# 只在顶层属主不对时递归修正，避免每次重启都遍历大量上传文件。
	if [ "$(stat -c '%u' "$data_dir")" != "$(id -u appuser)" ]; then
		chown -R appuser:appuser "$data_dir"
	fi
	exec su-exec appuser "$@"
fi

exec "$@"
