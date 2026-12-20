#!/bin/sh
# purrmit の Discord 連携を noticord に対して通しで確かめる E2E テスト。
# 使い方: NOTICORD_DIR=/path/to/noticord e2e/run.sh
set -eu
cd "$(dirname "$0")/.."
if [ -z "${NOTICORD_DIR:-}" ]; then
  echo "NOTICORD_DIR に noticord のチェックアウトを指定してください" >&2
  exit 1
fi
export NOTICORD_DIR
exec go test -tags e2e -count=1 -v ./e2e/...
