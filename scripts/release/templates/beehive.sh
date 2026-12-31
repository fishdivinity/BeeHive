#!/bin/sh
# 启动随包的 BeeHive；Web 与持久数据留在解压目录内，环境变量可覆盖以下默认值。
set -eu

ROOT=$(CDPATH= cd "$(dirname "$0")" && pwd -P)
DATA_DIR="${DATA_DIR:-$ROOT/data}"

export DATA_DIR
export WEB_STATIC_DIR="${WEB_STATIC_DIR:-$ROOT/web}"
export DATABASE_URL="${DATABASE_URL:-sqlite:///$DATA_DIR/beecount.db}"
export ATTACHMENT_STORAGE_DIR="${ATTACHMENT_STORAGE_DIR:-$DATA_DIR/attachments}"
export BACKUP_STORAGE_DIR="${BACKUP_STORAGE_DIR:-$DATA_DIR/backups}"
export BACKUP_STAGING_DIR="${BACKUP_STAGING_DIR:-$DATA_DIR/backup-staging}"
export RESTORE_DIR="${RESTORE_DIR:-$DATA_DIR/restore}"
export RAG_INDEX_CACHE_DIR="${RAG_INDEX_CACHE_DIR:-$DATA_DIR/rag-index}"
export RCLONE_CONFIG_PATH="${RCLONE_CONFIG_PATH:-$DATA_DIR/rclone.conf}"
export TMPDIR="${TMPDIR:-$DATA_DIR/tmp}"
export APP_ENV="${APP_ENV:-production}"

mkdir -p "$DATA_DIR" "$DATA_DIR/tmp"
cd "$ROOT"
exec "$ROOT/beehive" "$@"
