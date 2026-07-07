#!/usr/bin/env bash
#
# First-time setup helper for WSL2 / a Linux box. It:
#   1. checks you're on cgroup v2
#   2. builds both binaries (minidock + minidockd)
#   3. downloads a small Alpine root filesystem
#   4. starts the daemon, imports the rootfs, and runs a demo container
#
# Usage:  bash scripts/setup-wsl.sh
set -euo pipefail

cd "$(dirname "$0")/.."

echo "==> Checking cgroup v2..."
if [ "$(stat -fc %T /sys/fs/cgroup 2>/dev/null || true)" = "cgroup2fs" ]; then
  echo "    OK: cgroup v2 is mounted at /sys/fs/cgroup"
else
  echo "    WARNING: cgroup v2 not detected. --memory/--cpus/--pids may not apply."
fi

echo "==> Building minidock + minidockd..."
go build -o bin/minidock  ./cmd/minidock
go build -o bin/minidockd ./cmd/minidockd
echo "    Built ./bin/minidock and ./bin/minidockd"

echo "==> Downloading an Alpine mini rootfs..."
ARCH=x86_64
BASE="https://dl-cdn.alpinelinux.org/alpine/latest-stable/releases/${ARCH}"
FILE=$(curl -fsSL "${BASE}/latest-releases.yaml" \
  | grep -Eo 'alpine-minirootfs-[0-9.]+-'"${ARCH}"'\.tar\.gz' \
  | head -n1 || true)
if [ -z "${FILE:-}" ]; then
  echo "    Could not auto-detect the rootfs filename."
  echo "    Download alpine-minirootfs-*.tar.gz from ${BASE}/ and import it manually."
  exit 0
fi
echo "    Fetching ${FILE}"
curl -fsSLO "${BASE}/${FILE}"

echo "==> Starting the daemon (sudo, in the background)..."
sudo ./bin/minidockd >/tmp/minidockd.log 2>&1 &
DAEMON_PID=$!
# wait for the unix socket to appear
for _ in $(seq 1 20); do
  [ -S "${MINIDOCK_HOME:-$HOME/.minidock}/minidock.sock" ] && break
  sleep 0.2
done

echo "==> Importing as alpine:latest"
sudo ./bin/minidock import "${FILE}" alpine:latest

echo "==> Running a detached demo container"
sudo ./bin/minidock run -d --name demo alpine:latest /bin/sh -c 'echo hello from minidock; sleep 30'
sudo ./bin/minidock ps

echo
echo "==> Done. The daemon is running (pid ${DAEMON_PID}, log /tmp/minidockd.log)."
echo "    Try:"
echo "      sudo ./bin/minidock logs demo"
echo "      sudo ./bin/minidock exec demo ps -ef"
echo "      sudo ./bin/minidock stop demo"
echo "    Stop the daemon with:  sudo kill ${DAEMON_PID}"
