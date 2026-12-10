#!/bin/sh
set -eu

# 官方镜像以 root 启动，仅用于修正数据卷属主，随后立刻降权到 appuser。
# Linux 上 docker compose 的 bind mount（./data）若不存在会由 Docker 以
# root:root 创建，容器内的 appuser 无法写入，旧镜像会因此启动失败。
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
