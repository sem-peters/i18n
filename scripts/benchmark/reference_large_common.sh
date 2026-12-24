# Shared orchestration for the P4-010 reference large-operation benchmark
# suites (reference_copy, reference_exact_replace). Sourced by the suite
# wrappers after common.sh; requires benchmark_init to have run.
#
# Architecture (ADR-0059): each backend leg runs in its own Docker container
# so the PERF-004 application and database memory boundaries are disjoint,
# readable cgroup v2 paths — the host shell's own cgroup exposes no readable
# memory.current, so host-run memory measurement is impossible in this
# environment. Every boundary is published in the host cgroup namespace as
# /host-cgroup/docker/<container-id> (the host /sys/fs/cgroup bind-mounted
# read-only into the leg container): the application boundary is the leg
# container's own cgroup, the database boundary is the dedicated postgres
# server container's cgroup (postgres leg) or the snapshot-holder container's
# cgroup (sqlite leg — embedded SQLite shares the application process, so the
# holder is a real separate process pinning the leg's immutable snapshot
# database file; the mapping is published in the report boundary_note). A
# dedicated postgres:17 container (host port 5434, trust auth, user i18n)
# serves the postgres leg. The dataset fingerprint cache (the expensive
# 20,000,000-value scan) is shared across runs and suites under
# .tmp/benchmark-cache. Legs run sequentially; nothing else compute-heavy may
# run concurrently.

# reference_large_containers tracks the suite's containers for cleanup.
reference_large_containers=()

reference_large_cleanup() {
  set +e
  local c
  for c in ${reference_large_containers[@]+"${reference_large_containers[@]}"}; do
    [[ -n "$c" ]] && docker rm -f "$c" >/dev/null 2>&1
  done
  reference_large_containers=()
  set -e
}

# Chained EXIT trap: run container cleanup, then the common on-exit logic with
# the ORIGINAL exit status restored (benchmark_on_exit reads $? itself).
reference_large_on_exit() {
  local status=$?
  trap - EXIT
  set +e
  reference_large_cleanup
  ( exit "$status" )
  set -e
  benchmark_on_exit
}

# reference_large_container_id prints a container's full ID.
reference_large_container_id() {
  docker inspect -f '{{.Id}}' "$1"
}

reference_large_run() {
  local suite="$1"
  local smoke=0
  case "${SMOKE:-0}" in
    0) smoke=0 ;;
    1) smoke=1 ;;
    *)
      echo "error: SMOKE must be unset, 0, or 1; SMOKE=1 is a non-acceptance developer dry-run" >&2
      return 2
      ;;
  esac

  if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
    echo "error: docker is required for the reference large-operation suites (disjoint cgroup v2 memory boundaries per ADR-0059); no leg was executed" >&2
    return 2
  fi

  # Fresh per-run work root (never reused: the sqlite holder must never pin a
  # stale snapshot inode) plus the shared dataset fingerprint cache.
  local work_root="$root_dir/.tmp/benchmark-work/$benchmark_run_id"
  if [[ -e "$work_root" ]]; then
    echo "error: work root $work_root already exists" >&2
    return 2
  fi
  mkdir -p "$work_root"
  local cache_dir="$root_dir/.tmp/benchmark-cache"
  mkdir -p "$cache_dir"
  local bin="$work_root/benchmark-bin"

  echo "reference-large: building static benchmark binary (CGO_ENABLED=0)" >&2
  ( cd "$root_dir" && CGO_ENABLED=0 go build -o "$bin" ./cmd/benchmark )

  local image="postgres:17"
  if ! docker image inspect "$image" >/dev/null 2>&1; then
    echo "reference-large: pulling $image" >&2
    docker pull "$image" >&2
  fi

  cat > "$work_root/holder-entry.sh" <<'EOF'
#!/bin/sh
set -eu
exec "$1" "$2" -holder-file="$3"
EOF
  chmod +x "$work_root/holder-entry.sh"

  # Chain the common EXIT trap with container cleanup.
  trap reference_large_on_exit EXIT

  local -a mounts=(
    -v "$root_dir:$root_dir:ro"
    -v "$cache_dir:$cache_dir"
    -v "$work_root:$work_root"
    -v "$artifact_dir:$artifact_dir"
    -v "$evidence_dir:$evidence_dir"
    -v /sys/fs/cgroup:/host-cgroup:ro
  )
  local run_user="$(id -u):$(id -g)"
  # Portable node identity: /proc/sys/kernel/hostname with uname -n fallback,
  # failing closed when neither works (the bare `hostname` binary is not
  # present in this environment — P4-010 fix, ADR-0059).
  local node_name
  node_name=$(cat /proc/sys/kernel/hostname 2>/dev/null || true)
  if [[ -z "$node_name" ]]; then
    node_name=$(uname -n 2>/dev/null || true)
  fi
  if [[ -z "$node_name" ]]; then
    echo "error: cannot resolve the host node name (/proc/sys/kernel/hostname and uname -n both failed)" >&2
    return 2
  fi
  local -a smoke_args=()
  if [[ "$smoke" -eq 1 ]]; then
    smoke_args=(-smoke -skip-idle -skip-memory)
  fi

  # ---- sqlite leg (holder container = database cgroup boundary) ----
  local sqlite_leg_dir="$work_root/sqlite"
  mkdir -p "$sqlite_leg_dir"
  local holder_name="p4010-holder-$benchmark_run_id"
  echo "reference-large: starting sqlite snapshot holder container $holder_name" >&2
  docker run -d --name "$holder_name" --user "$run_user" \
    -v "$work_root:$work_root" \
    --entrypoint /bin/sh "$image" \
    "$work_root/holder-entry.sh" "$bin" "$suite" "$sqlite_leg_dir/snapshot.db" >&2
  reference_large_containers+=("$holder_name")
  local holder_id holder_cgroup
  holder_id=$(reference_large_container_id "$holder_name")
  holder_cgroup="/host-cgroup/docker/$holder_id"

  local sqlite_leg_name="p4010-sqlite-$benchmark_run_id"
  docker run -d --name "$sqlite_leg_name" --network host --user "$run_user" \
    "${mounts[@]}" \
    --entrypoint /bin/sh "$image" -c 'sleep infinity' >&2
  reference_large_containers+=("$sqlite_leg_name")
  local sqlite_leg_id sqlite_app_cgroup
  sqlite_leg_id=$(reference_large_container_id "$sqlite_leg_name")
  sqlite_app_cgroup="/host-cgroup/docker/$sqlite_leg_id"
  echo "reference-large: running sqlite leg (app boundary $sqlite_app_cgroup, database boundary $holder_cgroup)" >&2
  local sqlite_exit=0
  docker exec --user "$run_user" \
    -e I18N_BENCH_APP_CGROUP="$sqlite_app_cgroup" \
    -e I18N_BENCH_DB_CGROUP="$holder_cgroup" \
    -e I18N_BENCH_NODE="$node_name" \
    "$sqlite_leg_name" \
    "$bin" "$suite" -backend sqlite \
    -leg-output="$evidence_dir/leg-sqlite.json" \
    -leg-dir="$sqlite_leg_dir" \
    -cache-dir="$cache_dir" \
    -artifact-dir="$artifact_dir" \
    -root="$root_dir" \
    ${smoke_args[@]+"${smoke_args[@]}"} || sqlite_exit=$?
  echo "reference-large: sqlite leg exit=$sqlite_exit" >&2
  docker rm -f "$sqlite_leg_name" "$holder_name" >/dev/null 2>&1 || true
  reference_large_containers=()

  # ---- postgres leg (dedicated server container = database cgroup boundary) ----
  local pg_name="p4010-pg-$benchmark_run_id"
  local pg_port=5434
  echo "reference-large: starting dedicated postgres container $pg_name (port $pg_port)" >&2
  docker run -d --name "$pg_name" --network host \
    -e POSTGRES_HOST_AUTH_METHOD=trust \
    -e POSTGRES_USER=i18n \
    -e POSTGRES_DB=i18n \
    "$image" -c port="$pg_port" >&2
  reference_large_containers+=("$pg_name")
  local pg_ready=0
  local attempt
  for attempt in $(seq 1 60); do
    if docker exec "$pg_name" pg_isready -h 127.0.0.1 -p "$pg_port" -U i18n >/dev/null 2>&1; then
      pg_ready=1
      break
    fi
    sleep 2
  done
  if [[ "$pg_ready" -ne 1 ]]; then
    echo "error: postgres container $pg_name did not become ready on port $pg_port" >&2
    return 1
  fi
  local pg_id pg_cgroup
  pg_id=$(reference_large_container_id "$pg_name")
  pg_cgroup="/host-cgroup/docker/$pg_id"
  local pg_dsn="postgres://i18n@127.0.0.1:$pg_port/postgres?sslmode=disable"

  local postgres_leg_dir="$work_root/postgres"
  mkdir -p "$postgres_leg_dir"
  local postgres_leg_name="p4010-postgres-$benchmark_run_id"
  docker run -d --name "$postgres_leg_name" --network host --user "$run_user" \
    "${mounts[@]}" \
    --entrypoint /bin/sh "$image" -c 'sleep infinity' >&2
  reference_large_containers+=("$postgres_leg_name")
  local postgres_leg_id postgres_app_cgroup
  postgres_leg_id=$(reference_large_container_id "$postgres_leg_name")
  postgres_app_cgroup="/host-cgroup/docker/$postgres_leg_id"
  echo "reference-large: running postgres leg (app boundary $postgres_app_cgroup, database boundary $pg_cgroup)" >&2
  local postgres_exit=0
  docker exec --user "$run_user" \
    -e I18N_BENCH_APP_CGROUP="$postgres_app_cgroup" \
    -e I18N_BENCH_DB_CGROUP="$pg_cgroup" \
    -e I18N_BENCH_PG_ADMIN_DSN="$pg_dsn" \
    -e I18N_BENCH_NODE="$node_name" \
    "$postgres_leg_name" \
    "$bin" "$suite" -backend postgres \
    -leg-output="$evidence_dir/leg-postgres.json" \
    -leg-dir="$postgres_leg_dir" \
    -cache-dir="$cache_dir" \
    -artifact-dir="$artifact_dir" \
    -root="$root_dir" \
    ${smoke_args[@]+"${smoke_args[@]}"} || postgres_exit=$?
  echo "reference-large: postgres leg exit=$postgres_exit" >&2
  docker rm -f "$postgres_leg_name" "$pg_name" >/dev/null 2>&1 || true
  reference_large_containers=()

  # ---- merge on the host through the common native-execution machinery ----
  # A leg that failed technically still wrote its report when it could; a
  # missing report makes the merge fail and the adapter publish an honest
  # failed envelope. Either way no result is hidden.
  local -a leg_reports=()
  local report
  for report in "$evidence_dir/leg-sqlite.json" "$evidence_dir/leg-postgres.json"; do
    if [[ -s "$report" ]]; then
      leg_reports+=("$report")
    else
      echo "reference-large: WARNING: leg report missing: $report" >&2
    fi
  done
  if [[ "${#leg_reports[@]}" -ne 2 ]]; then
    echo "error: both leg reports are required for the merge; got ${#leg_reports[@]}" >&2
    return 1
  fi
  benchmark_run_native -merge -legs "${leg_reports[0]},${leg_reports[1]}"
  benchmark_adapt -profile-file="$root_dir/docs/contract/benchmark-profile-v1.json"
}
