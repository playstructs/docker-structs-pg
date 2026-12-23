#!/usr/bin/env bash
# Shared helpers for postgres init/start/stop (Debian/Ubuntu layout).

set -euo pipefail

# Lock file on the shared pgdata volume. Advisory flock locks on this inode
# are enforced by the host kernel across container PID namespaces, which is
# the one cross-container signal pg_lsclusters (PID-namespace bound) cannot
# see. Used to guarantee a single postmaster ever touches the data dir.
POSTGRES_DATADIR_LOCK_FILE="/var/lib/postgresql/structs-postmaster.flock"

pg_version_dir() {
  # Use the same cluster as the image build, regardless of other config directories.
  echo "${PG_MAJOR:-18}"
}

pg_conf_dir() {
  echo "/etc/postgresql/$(pg_version_dir)/main"
}

pg_data_dir() {
  echo "/var/lib/postgresql/$(pg_version_dir)/main"
}

pg_cluster() {
  echo "main"
}

postgres_is_running() {
  local ver cluster status
  ver="$(pg_version_dir)"
  cluster="$(pg_cluster)"
  # pg_lsclusters output (with -h to suppress header):
  #   Ver Cluster Port Status Owner    Data directory                     Log file
  status="$(pg_lsclusters -h "${ver}" "${cluster}" 2>/dev/null | awk '{print $4}')"
  [[ "${status}" == "online" ]]
}

postgres_wait_ready() {
  local tries="${1:-60}"
  local i
  for ((i = 1; i <= tries; i++)); do
    if pg_isready -h localhost -p "${PGPORT:-5432}" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  echo "postgres did not become ready within ${tries}s" >&2
  return 1
}

# Acquire an exclusive, non-blocking advisory lock on the shared pgdata
# volume. fd 9 stays open for the lifetime of the calling shell, so the
# lock is held until this process exits (and auto-released by the kernel
# on crash/kill -- no stale locks). Returns 1 if another container's
# postmaster already owns the data dir.
postgres_acquire_datadir_lock() {
  exec 9>"${POSTGRES_DATADIR_LOCK_FILE}" || return 1
  flock -n 9
}

postgres_start() {
  local ver cluster
  ver="$(pg_version_dir)"
  cluster="$(pg_cluster)"
  if postgres_is_running; then
    echo "postgres already running (${ver}/${cluster})"
    postgres_wait_ready
    return 0
  fi
  echo "starting postgres (${ver}/${cluster})..."
  # pg_ctlcluster is Debian's wrapper around pg_ctl. It knows about the
  # split between /var/lib/postgresql (data) and /etc/postgresql (config)
  # and runs the server as the postgres user. Plain pg_ctl -D <datadir>
  # cannot find postgresql.conf on Debian without extra -o flags.
  # --skip-systemctl-redirect prevents an attempted handoff to systemctl
  # in containers where systemd is absent.
  pg_ctlcluster --skip-systemctl-redirect "${ver}" "${cluster}" start -- -w -t 120
  postgres_wait_ready
}

postgres_stop() {
  local mode="${1:-fast}"
  local timeout="${2:-115}"
  local ver cluster
  ver="$(pg_version_dir)"
  cluster="$(pg_cluster)"
  if ! postgres_is_running; then
    echo "postgres not running"
    return 0
  fi
  echo "stopping postgres (${ver}/${cluster}, mode=${mode}, timeout=${timeout}s)..."
  pg_ctlcluster --skip-systemctl-redirect "${ver}" "${cluster}" stop -- -m "${mode}" -w -t "${timeout}"
}

postgres_postmaster_pid() {
  local pidfile
  pidfile="$(pg_data_dir)/postmaster.pid"
  if [[ ! -f "${pidfile}" ]]; then
    return 1
  fi
  head -1 "${pidfile}"
}

# Apply shared_buffers from POSTGRES_MEMORY_MB (~25% of limit) or POSTGRES_SHARED_BUFFERS.
postgres_apply_memory_settings() {
  local confdir dropin shared
  confdir="$(pg_conf_dir)"
  dropin="${confdir}/conf.d/structs-memory.conf"
  mkdir -p "${confdir}/conf.d"

  if [[ -n "${POSTGRES_SHARED_BUFFERS:-}" ]]; then
    shared="${POSTGRES_SHARED_BUFFERS}"
  elif [[ -n "${POSTGRES_MEMORY_MB:-}" ]]; then
    local mb quarter
    mb="${POSTGRES_MEMORY_MB}"
    quarter=$((mb / 4))
    if [[ "${quarter}" -lt 128 ]]; then
      quarter=128
    fi
    shared="${quarter}MB"
  else
    return 0
  fi

  cat >"${dropin}" <<EOF
# Generated at container start from POSTGRES_MEMORY_MB / POSTGRES_SHARED_BUFFERS.
shared_buffers = ${shared}
EOF
  chown postgres:postgres "${dropin}"
  echo "memory settings: shared_buffers=${shared} (${dropin})"
}

# Ensure pg_stat_statements is preloaded. The structs-pg change
# extension-pg-stat-statements-20260914 CREATEs the extension once the
# library is in shared_preload_libraries. A conf.d drop-in overrides the
# volume's postgresql.conf so existing pgetc stacks pick this up on
# restart without a manual rewrite.
postgres_apply_preload_libraries() {
  local confdir dropin
  confdir="$(pg_conf_dir)"
  dropin="${confdir}/conf.d/structs-preload.conf"
  mkdir -p "${confdir}/conf.d"

  cat >"${dropin}" <<EOF
# Generated at container start. pg_stat_statements must be preloaded
# before CREATE EXTENSION can record statement statistics.
shared_preload_libraries = 'timescaledb,pg_cron,pg_stat_statements'
EOF
  chown postgres:postgres "${dropin}"
  echo "preload libraries: timescaledb,pg_cron,pg_stat_statements (${dropin})"
}

# WAL / checkpoint sizing for sync-state catch-up. A from-zero replay of
# structstestnet-111 (2.77M blocks, 4.3 GB database) wrote 143 GB of WAL and
# 224 of 341 checkpoints were forced by the 1 GB default max_wal_size; every
# forced checkpoint restarts full-page writes. pg_wal can grow to roughly
# max_wal_size on disk. Reload-only GUCs.
postgres_apply_wal_settings() {
  local confdir dropin
  confdir="$(pg_conf_dir)"
  dropin="${confdir}/conf.d/structs-wal.conf"
  mkdir -p "${confdir}/conf.d"

  cat >"${dropin}" <<EOF
# Generated at container start from POSTGRES_MAX_WAL_SIZE / POSTGRES_WAL_COMPRESSION
# / POSTGRES_CHECKPOINT_TIMEOUT.
max_wal_size = ${POSTGRES_MAX_WAL_SIZE:-8GB}
min_wal_size = ${POSTGRES_MIN_WAL_SIZE:-1GB}
checkpoint_timeout = ${POSTGRES_CHECKPOINT_TIMEOUT:-15min}
wal_compression = ${POSTGRES_WAL_COMPRESSION:-lz4}
EOF
  chown postgres:postgres "${dropin}"
  echo "wal settings: max_wal_size=${POSTGRES_MAX_WAL_SIZE:-8GB} checkpoint_timeout=${POSTGRES_CHECKPOINT_TIMEOUT:-15min} wal_compression=${POSTGRES_WAL_COMPRESSION:-lz4} (${dropin})"
}

# track_functions=pl so api_work_refresh, planet_activity_attribute,
# stat_rollup_snapshot and the reconcilers show up in pg_stat_user_functions.
# Reload-only GUC; a conf.d drop-in overrides an existing pgetc volume.
postgres_apply_stats_settings() {
  local confdir dropin
  confdir="$(pg_conf_dir)"
  dropin="${confdir}/conf.d/structs-stats.conf"
  mkdir -p "${confdir}/conf.d"

  cat >"${dropin}" <<EOF
# Generated at container start. Procedural-language function stats only.
track_functions = pl
EOF
  chown postgres:postgres "${dropin}"
  echo "function tracking: pl (${dropin})"
}

# A dedicated TSA login follows the stack's existing webapp connection policy.
# Copy the TLS rule (CIDR, authentication method and options) rather than
# introducing a broader trust rule. Respect an explicitly configured TSA rule.
postgres_apply_tsa_hba() {
  local hba temporary
  hba="$(pg_conf_dir)/pg_hba.conf"
  if awk '$1 !~ /^#/ {n=split($3,users,","); for (i=1;i<=n;i++) if (users[i]=="structs_tsa") found=1} END {exit !found}' "${hba}"; then
    return 0
  fi
  temporary="$(mktemp "${hba}.tsa.XXXXXX")"
  if awk '{print} $1=="hostssl" && $2=="structs" && $3=="structs_webapp" {$3="structs_tsa"; print; found=1} END {exit !found}' "${hba}" >"${temporary}"; then
    chmod --reference="${hba}" "${temporary}"
    chown --reference="${hba}" "${temporary}"
    mv "${temporary}" "${hba}"
    echo "TSA database access follows the existing webapp TLS rule"
  else
    rm -f "${temporary}"
    echo "No webapp TLS rule to inherit; configure structs_tsa access explicitly" >&2
  fi
}
