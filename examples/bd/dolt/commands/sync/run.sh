#!/bin/sh
# gc dolt sync — Push Dolt databases to their configured remotes.
#
# Uses the live Dolt SQL server when reachable so sync does not restart
# active databases. Falls back to CLI mode only when no server is running.
# Pushes committed branch state only; it does not auto-commit working
# changes before pushing.
# Use --gc to purge closed ephemeral beads before syncing.
# Use --dry-run to preview without pushing.
#
# On a bd-owned proxied city (see proxied_scope.sh) there is no managed server
# to dial: bd starts and owns each scope's sql-server. Sync then reaches every
# bead scope — the city and each rig that is neither the HQ entry nor
# suspended — through `gc bd --city <city> [--rig <rig>] sql --csv`, one
# statement per call, and applies the same remote selection and fast-forward
# rules to each scope's database. A suspended rig is left cold: any bd call
# would restart its retired proxy. --gc is refused there (purge each scope
# with `gc bd purge`).
#
# Fork: on a proxied city each push runs inside bd's Dolt child, in that
# child's environment, and gc strips secret-named variables (TOKEN, SECRET,
# PASSWORD, ACCESS_KEY, CREDENTIAL) from the bd it starts. Credentials for a
# network remote must therefore come from files (`dolt creds`,
# ~/.aws/credentials) or ssh-agent, never from environment variables.
#
# Refspec resolution (per database):
#   1. GC_DOLT_REFSPEC_<DB_UPPER> env var override, in <local>:<remote> form
#      (e.g. GC_DOLT_REFSPEC_GA=main:gascity-3). DB name is uppercased with
#      '-' replaced by '_' to derive the env var key; database names that
#      differ only by '-' vs '_' intentionally share the same env var key.
#   2. Default: the database's active branch is pushed to a same-named branch
#      on the remote (i.e. <active>:<active>). This works transparently for the
#      common case where local and remote branch names match, including 'main'
#      on legacy setups.
#   3. Fallback when active_branch() cannot be resolved (or in CLI mode): 'main'.
#
# Remote resolution (per database):
#   1. GC_DOLT_REMOTE_<DB_UPPER> env var override, naming a configured remote
#      by name (same key derivation as GC_DOLT_REFSPEC_<DB_UPPER> above). This
#      pins the remote regardless of scheme — an explicit override is by
#      definition intentional, so it is honored even for a non-local remote.
#   2. No override: the first file:// remote in name-sorted order wins,
#      deterministically and independent of whatever order the database
#      itself returns candidates in (gc-fqi7kq: an unordered SELECT made
#      this pick 1-of-N at random, occasionally selecting a public network
#      remote for private fleet data). Preferring file:// keeps local/backup
#      remotes from losing to a network remote by accident.
#   3. No override and no candidate is file://: ambiguous by policy,
#      REGARDLESS of how many remotes are configured — including exactly
#      one. Sync skips the database and reports why rather than pushing
#      private data to a network remote by default; set the override
#      (case 1) to choose one deliberately.
#
# Environment:
#   GC_CITY_PATH                          (required) — city root
#   GC_DOLT_PORT                          (required on managed cities) — managed dolt port
#   GC_DOLT_USER                          (default: root)
#   GC_DOLT_PASSWORD                      (optional)
#   GC_DOLT_REMOTE_<DB>                   (optional) — select which remote to
#                     push to when a database has several, or to permit
#                     pushing to a non-file:// remote (see Remote resolution).
#                     On a proxied city DOLT_FETCH and DOLT_PUSH run inside
#                     bd's db-proxy-child sql-server, so remote credentials
#                     (ssh, git, aws) come from the environment of the process
#                     that started that child, not from the gc dolt sync caller.
#   GC_DOLT_SYNC_PUSH_TIMEOUT_SECS
#     (default: 1800) — wall-clock bound for SQL-mode remote push. Increase for
#                     slow links or large first pushes (a multi-GB first push to
#                     a fresh remote can exceed the prior fixed 120s ceiling).
#                     Metadata queries (remote lookup, active branch) keep their
#                     own 120s bound.
#   GC_DOLT_SYNC_DRAIN_ATTEMPTS
#     (default: 3)    — --drain only. How many push+verify rounds a single store
#                     gets before it is declared undrainable and reported under
#                     'BACKLOG NOT DRAINED:'. See ADR-0064 D1.
#   GC_DOLT_SYNC_FETCH_ATTEMPTS
#     (default: 5)    — tries for the read-only pre-push fetch, 1 to 20. The
#                     fetch, not the push, is what loses to a short server read
#                     timeout on a store that is cold for the current server
#                     lifetime; it is idempotent and its remote cache warms
#                     across attempts, so retrying converges (vp-q3kp).
#   GC_DOLT_SYNC_FETCH_RETRY_DELAY_SECS
#     (default: 2)    — backoff between fetch attempts, 0 to 60. 0 means retry
#                     at once.
#   GC_DOLT_SYNC_FETCH_RETRY_BUDGET_SECS
#     (default: 300)  — run-level cap on retrying, 0 to 3600. Once the run's
#                     cumulative fetch time (attempts plus backoff) reaches it,
#                     no further retries are taken and every later store gets a
#                     single attempt. 300 is half of dolt-remotes-patrol's 600s
#                     deadline. 0 disables retries.
set -e

dry_run=false
force=false
do_gc=false
db_filter=""
# ADR-0064 D1/D3. --drain is the delivery-window mode: every store must be
# driven to a VERIFIED zero backlog, and a store that cannot get there is a
# terminal, named, non-zero failure. Off by default so the routine sync patrol
# keeps its current semantics — on a live (non-quiesced) city new commits can
# legitimately land between push and verification, and failing the patrol for
# that would be a false alarm. The residual is still measured and reported in
# both modes; only the enforcement is gated.
drain=false

while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) dry_run=true; shift ;;
    --force)   force=true; shift ;;
    --gc)      do_gc=true; shift ;;
    --drain)   drain=true; shift ;;
    --db)      db_filter="$2"; shift 2 ;;
    -h|--help)
      echo "Usage: gc dolt sync [--dry-run] [--force] [--gc] [--drain] [--db NAME]"
      echo ""
      echo "Fast-forward-push Dolt databases to their configured remotes."
      echo "Each database is fetched and classified against its remote; only"
      echo "fast-forward (ahead-only or first) pushes proceed. A behind or"
      echo "diverged database is refused with an actionable status and is never"
      echo "force-pushed. This keeps shared multi-writer databases safe."
      echo ""
      echo "Flags:"
      echo "  --dry-run   Show the per-database classification without pushing"
      echo "              (fetches read-only to classify; makes no other change)"
      echo "  --force     Force-push to remotes (bypasses the fast-forward check)"
      echo "  --gc        Purge closed ephemeral beads before sync"
      echo "  --drain     Delivery-window mode (ADR-0064): re-verify each store's"
      echo "              backlog after pushing and re-push until it reaches zero."
      echo "              A store still carrying undelivered commits is reported"
      echo "              terminally under 'BACKLOG NOT DRAINED:' and the run exits"
      echo "              non-zero. Intended for a quiesced city; on a live city"
      echo "              new commits can arrive mid-run and read as a residual."
      echo "  --db NAME   Sync only the named database"
      echo ""
      echo "On a bd-owned proxied city each bead scope (the city and every active"
      echo "rig) is synced through 'gc bd sql'; --gc is refused there."
      echo ""
      echo "Policy:"
      echo "  Create .no-sync in a database's .beads/dolt/<db>/ directory to"
      echo "  exclude it from sync (reported as 'skipped (.no-sync)')."
      echo ""
      echo "Environment:"
      echo "  GC_DOLT_REMOTE_<DB>                  Select which remote to push to when a database has several"
      echo "                                       (also the only way to push to a non-file:// remote)"
      echo "  GC_DOLT_SYNC_FETCH_TIMEOUT_SECS      pre-push fetch bound (default 60)"
      echo "  GC_DOLT_SYNC_FETCH_ATTEMPTS          pre-push fetch tries, 1-20 (default 5)"
      echo "  GC_DOLT_SYNC_FETCH_RETRY_DELAY_SECS  backoff between tries, 0-60 (default 2)"
      echo "  GC_DOLT_SYNC_FETCH_RETRY_BUDGET_SECS run fetch time after which no store retries, 0-3600 (default 300)"
      echo "  GC_DOLT_SYNC_PUSH_TIMEOUT_SECS       push bound (default 1800)"
      echo "  GC_DOLT_SYNC_DRAIN_ATTEMPTS          --drain push+verify rounds (default 3)"
      exit 0
      ;;
    *) echo "gc dolt sync: unknown flag: $1" >&2; exit 1 ;;
  esac
done

case "$(printf '%s' "$db_filter" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//' | tr '[:upper:]' '[:lower:]')" in
  information_schema|mysql|dolt_cluster|performance_schema|sys|__gc_probe)
  echo "gc dolt sync: reserved Dolt database name: $(printf '%s' "$db_filter" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//') (used internally by Dolt or gc)" >&2
  exit 1
  ;;
esac

: "${GC_DOLT_USER:=root}"
PACK_DIR="${GC_PACK_DIR:-$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)}"
# Sync handles bd-owned proxied scopes itself (through gc bd) instead of
# taking runtime.sh's lifecycle no-op.
GC_DOLT_PROXIED_HANDLED=1
. "$PACK_DIR/assets/scripts/runtime.sh"
proxied=false
[ "${GC_DOLT_SCOPE_BD_PROXIED:-0}" = "1" ] && proxied=true

beads_bd="$GC_BEADS_BD_SCRIPT"
data_dir="$DOLT_DATA_DIR"

# Wall-clock bound for SQL-mode remote push (seconds). Defaults to 1800s; the
# prior fixed 120s ceiling SIGKILLed large first pushes that succeed when issued
# directly to the running sql-server. An explicitly-empty / non-numeric / any
# numeric-zero value is rejected (not silently defaulted) so a misconfigured
# bound fails loud instead of producing a misleading "TIMEOUT after 0s".
# Validated before any per-database logic so an invalid value aborts before any
# db is touched.
#
# A valid value is non-empty, all-digit, and has at least one non-zero digit.
# Matching only the literal "0" would let leading-zero forms ("00", "000")
# through; GNU `timeout` treats a 0 duration as "disable the timeout", which
# would run the push UNBOUNDED — the exact anti-hang outcome this bound exists
# to prevent. The first arm rejects empty/non-digit input; the second accepts
# any all-digit string containing a non-zero digit; the default arm rejects the
# remaining all-digit-but-all-zero forms.
push_timeout="${GC_DOLT_SYNC_PUSH_TIMEOUT_SECS-1800}"
case "$push_timeout" in
  ''|*[!0-9]*) push_timeout_valid=false ;;
  *[1-9]*)     push_timeout_valid=true ;;
  *)           push_timeout_valid=false ;;
esac
if [ "$push_timeout_valid" != true ]; then
  printf 'gc dolt sync: invalid GC_DOLT_SYNC_PUSH_TIMEOUT_SECS=%s (must be a positive integer)\n' \
    "$push_timeout" >&2
  exit 2
fi

# Wall-clock bound for the SQL-mode pre-push fetch (seconds). Defaults to 60s.
# A hung fetch against a sick remote must not stall the whole patrol, so the
# fetch is bounded and a timeout skips that database without pushing. Validated
# with the same rules as the push timeout (reject empty / non-numeric /
# all-zero — GNU `timeout 0` disables the timeout, i.e. unbounded).
fetch_timeout="${GC_DOLT_SYNC_FETCH_TIMEOUT_SECS-60}"
case "$fetch_timeout" in
  ''|*[!0-9]*) fetch_timeout_valid=false ;;
  *[1-9]*)     fetch_timeout_valid=true ;;
  *)           fetch_timeout_valid=false ;;
esac
if [ "$fetch_timeout_valid" != true ]; then
  printf 'gc dolt sync: invalid GC_DOLT_SYNC_FETCH_TIMEOUT_SECS=%s (must be a positive integer)\n' \
    "$fetch_timeout" >&2
  exit 2
fi

# ADR-0064 D1 step 2: how many push+verify rounds a single store gets before it
# is declared undrainable. The 2026-08-04 window pushed ONCE per store and hq
# came out at ~2 unpushed, with vp/va/vr falling out again within hours on the
# same server — push cost is driven by backlog as well as by cold/warm, so a
# missed window makes the next push bigger and the two compound into a ratchet.
# Bounded rather than unbounded: on a quiesced city the residual converges in a
# round or two, and a store that will not converge must be *reported*, not
# retried forever while the city waits to be admitted. Same validation rules as
# the timeouts above (reject empty / non-numeric / all-zero).
drain_attempts="${GC_DOLT_SYNC_DRAIN_ATTEMPTS-3}"
case "$drain_attempts" in
  ''|*[!0-9]*) drain_attempts_valid=false ;;
  *[1-9]*)     drain_attempts_valid=true ;;
  *)           drain_attempts_valid=false ;;
esac
if [ "$drain_attempts_valid" != true ]; then
  printf 'gc dolt sync: invalid GC_DOLT_SYNC_DRAIN_ATTEMPTS=%s (must be a positive integer)\n' \
    "$drain_attempts" >&2
  exit 2
fi

# Attempt budget for the pre-push fetch (vp-q3kp). Defaults to 5.
#
# The cost is cold-vs-warm, not delta size. A store's first remote operation in
# a sql-server lifetime must spool the remote's blobs (the git blobstore has no
# server-side range read); every later operation on that store in the same
# lifetime is sub-second. On a short server read timeout the cold operation is
# what dies, and because the FETCH runs first, the push is never attempted. A
# single-attempt fetch turns "this store is cold" into "skipped (NOT pushed)"
# for the whole server lifetime.
#
# A retry is correct here and would not be for a push: the fetch is read-only
# and idempotent, so a torn fetch loses nothing, and partial spool progress is
# retained across attempts, so retrying pays the cold cost in installments that
# each fit inside the deadline.
#
# Measured from cold on a 9-store fleet 2026-08-04, read_timeout_millis=15000
# (dolt 2.2.3, git+ssh remotes), attempts to converge vs git-remote-cache size:
#
#   vg 1 (5.7M) · vl 1 (12M) · vw 1 (57M) · vm 2 (342M) · vr 2 (465M)
#   va 3 (871M) · vp 4 (799M) · hq NEVER (2.1G)
#
# 5 covers every store that converged, with one attempt of margin over the
# worst. It deliberately does not chase hq, which advanced 4 KB per attempt
# against a 2.24 GB cache and did not converge in 12 attempts in one window:
# a larger default would only burn cycle time. Such a store is reported as the
# cold-open wall for the run (vp-9v6f9), and the next cycle continues its
# warm-up from the progress already kept.
#
# bounded_int <value> <min> <max> — print <value> with leading zeros
# stripped when it is an all-digit integer within [min, max]; otherwise return
# 1. The digit-count check runs before any numeric comparison: an integer the
# shell's [ cannot represent (e.g. 99999999999999999999) makes every
# comparison fail, which in a retry loop's exit test means it never exits.
# Normalizing also keeps a leading-zero value from reading as octal in $(( )).
bounded_int() {
  case "$1" in
    ''|*[!0-9]*) return 1 ;;
  esac
  _bi=$(printf '%s' "$1" | sed 's/^0*//')
  [ -n "$_bi" ] || _bi=0
  [ "${#_bi}" -le "${#3}" ] || return 1
  [ "$_bi" -ge "$2" ] && [ "$_bi" -le "$3" ] || return 1
  printf '%s\n' "$_bi"
}

# Same fail-loud rule as the bounds above: a zero, non-numeric or out-of-range
# budget aborts rather than silently meaning "once", "never" or "forever".
fetch_attempts=$(bounded_int "${GC_DOLT_SYNC_FETCH_ATTEMPTS-5}" 1 20) || {
  printf 'gc dolt sync: invalid GC_DOLT_SYNC_FETCH_ATTEMPTS=%s (must be an integer from 1 to 20)\n' \
    "${GC_DOLT_SYNC_FETCH_ATTEMPTS-}" >&2
  exit 2
}

# Backoff between fetch attempts (seconds). Defaults to 2. Unlike the bounds
# above, 0 is valid and means "retry at once": it is a delay, not a ceiling.
fetch_retry_delay=$(bounded_int "${GC_DOLT_SYNC_FETCH_RETRY_DELAY_SECS-2}" 0 60) || {
  printf 'gc dolt sync: invalid GC_DOLT_SYNC_FETCH_RETRY_DELAY_SECS=%s (must be an integer from 0 to 60)\n' \
    "${GC_DOLT_SYNC_FETCH_RETRY_DELAY_SECS-}" >&2
  exit 2
}

# Run-level retry budget (seconds). Defaults to 300. The run is sequential
# across databases, and after a server restart every store is cold at once: a
# listener-killed attempt costs ~15.5s, so a full 5-attempt budget is ~85s per
# store and ~770s for a 9-store fleet, past dolt-remotes-patrol's 600s
# deadline. Once the run's cumulative fetch time (attempts plus backoff)
# reaches this budget no further retries are taken, and every later store gets
# a single attempt. 300 is half the order deadline: the retries already taken
# can overshoot it by at most one attempt and one backoff, and the other half
# is left for the remaining stores' single attempts and the pushes. 0 disables
# retries.
fetch_retry_budget="${GC_DOLT_SYNC_FETCH_RETRY_BUDGET_SECS-300}"
fetch_retry_budget=$(bounded_int "$fetch_retry_budget" 0 3600) || {
  printf 'gc dolt sync: invalid GC_DOLT_SYNC_FETCH_RETRY_BUDGET_SECS=%s (must be an integer from 0 to 3600)\n' \
    "${GC_DOLT_SYNC_FETCH_RETRY_BUDGET_SECS-}" >&2
  exit 2
}
# Cumulative pre-push fetch time this run, across every store.
fetch_spent=0

if [ "$proxied" = true ] && [ "$do_gc" = true ]; then
  echo "gc dolt sync: --gc is not supported on bd-owned proxied scopes; purge each scope with 'gc bd purge' instead" >&2
  exit 2
fi

# Check if server is running.
is_running() {
  managed_runtime_tcp_reachable "$GC_DOLT_PORT"
}

# routes_files — emit one routes.jsonl path per line.
# Uses gc rig list --json when available so external rigs are included.
# Falls back to a filesystem glob when gc is absent.
routes_files() {
  printf '%s\n' "$GC_CITY_PATH/.beads/routes.jsonl"

  if command -v gc >/dev/null 2>&1; then
    rig_paths=$(gc rig list --json 2>/dev/null \
      | if command -v jq >/dev/null 2>&1; then
          jq -r '.rigs[].path' 2>/dev/null
        else
          grep '"path"' | sed 's/.*"path": *"//;s/".*//'
        fi) || true
    if [ -n "$rig_paths" ]; then
      printf '%s\n' "$rig_paths" | while IFS= read -r p; do
        [ -n "$p" ] && printf '%s\n' "$p/.beads/routes.jsonl"
      done
      return
    fi
  fi

  # Fallback: scan local rigs/ directory only. Cannot discover external rigs
  # when gc is unavailable — acceptable degradation.
  find "$GC_CITY_PATH/rigs" -path '*/.beads/routes.jsonl' 2>/dev/null || true
}

valid_database_name() {
  case "$1" in
    [A-Za-z0-9_]*)
      case "$1" in *[!A-Za-z0-9_-]*) return 1 ;; *) return 0 ;; esac
      ;;
    *) return 1 ;;
  esac
}

valid_remote_name() {
  case "$1" in
    [A-Za-z0-9_.-]*)
      case "$1" in *[!A-Za-z0-9_.-]*) return 1 ;; *) return 0 ;; esac
      ;;
    *) return 1 ;;
  esac
}

valid_branch_name() {
  case "$1" in
    -*|.*|*..*|*@{*) return 1 ;;
    [A-Za-z0-9_.-]*)
      case "$1" in *[!A-Za-z0-9_./-]*) return 1 ;; *) return 0 ;; esac
      ;;
    *) return 1 ;;
  esac
}

# db_env_key <db> — uppercase a database name and replace '-' with '_' to form
# an env-var key segment (shared by GC_DOLT_REFSPEC_<KEY> and
# GC_DOLT_REMOTE_<KEY>). Returns 1 if the name itself is invalid. Empty stdout
# with a 0 return means the name is valid but its uppercased form still
# contains characters that cannot form a bare env var name (e.g. '.') — no
# override is possible for it; callers treat that as "no override" rather
# than an error.
db_env_key() {
  valid_database_name "$1" || return 1
  key=$(printf '%s' "$1" | tr 'a-z-' 'A-Z_')
  case "$key" in
    *[!A-Z0-9_]*) return 0 ;;
  esac
  printf '%s' "$key"
}

# refspec_env_value <db> — emit the GC_DOLT_REFSPEC_<DB_UPPER> override, if any.
refspec_env_value() {
  key=$(db_env_key "$1") || return 1
  [ -z "$key" ] && return 0
  eval "printf '%s' \"\${GC_DOLT_REFSPEC_$key:-}\""
}

# remote_env_value <db> — emit the GC_DOLT_REMOTE_<DB_UPPER> override, if any.
# See select_remote for how this pins remote selection.
remote_env_value() {
  key=$(db_env_key "$1") || return 1
  [ -z "$key" ] && return 0
  eval "printf '%s' \"\${GC_DOLT_REMOTE_$key:-}\""
}

warn_refspec_fallback() {
  printf '  %s: WARN: active branch unresolved; falling back to main\n' "$1" >&2
}

# refspec_parts <refspec> — split <local>:<remote> into two lines.
# A bare <branch> expands to <branch>:<branch>. Returns 1 if either side is
# empty or invalid.
refspec_parts() {
  rs="$1"
  case "$rs" in
    *:*)
      l=${rs%%:*}
      r=${rs#*:}
      ;;
    *)
      l="$rs"
      r="$rs"
      ;;
  esac
  [ -z "$l" ] && return 1
  [ -z "$r" ] && return 1
  valid_branch_name "$l" || return 1
  valid_branch_name "$r" || return 1
  printf '%s\n%s\n' "$l" "$r"
}

# dolt_sql QUERY [TIMEOUT_SECS] — run a SQL query against the live server under a
# wall-clock bound. The optional second arg overrides the bound; it defaults to
# 120s, which is sized for SHORT METADATA QUERIES ONLY (remote lookup,
# active_branch). This is a load-bearing contract: any data-transfer operation
# (e.g. DOLT_PUSH) MUST pass its own larger bound, or it will silently re-hit
# this 120s ceiling and be SIGKILLed mid-transfer.
dolt_sql() {
  query="$1"
  tmo="${2:-120}"
  host="${GC_DOLT_HOST:-127.0.0.1}"
  export DOLT_CLI_PASSWORD="${GC_DOLT_PASSWORD:-}"
  run_bounded "$tmo" dolt --host "$host" --port "$GC_DOLT_PORT" --user "$GC_DOLT_USER" --no-tls \
    sql --result-format csv -q "$query"
}

# SCOPE_RIG names the rig whose bead scope scope_bd_bounded reaches; empty
# means the city scope. Only the proxied path sets it.
SCOPE_RIG=""

# scope_bd_bounded SECS ARGS... — run `gc bd ARGS...` against the current bead
# scope under a wall-clock bound. gc picks the scope's transport, so this works
# without any managed Dolt endpoint.
scope_bd_bounded() {
  sb_secs="$1"
  shift
  if [ -n "$SCOPE_RIG" ]; then
    (cd "$GC_CITY_PATH" && run_bounded "$sb_secs" gc bd --city "$GC_CITY_PATH" --rig "$SCOPE_RIG" "$@")
  else
    (cd "$GC_CITY_PATH" && run_bounded "$sb_secs" gc bd --city "$GC_CITY_PATH" "$@")
  fi
}

# db_sql <db> QUERY [TIMEOUT_SECS] — run one SQL statement against database
# <db> and print CSV. On a managed city that is the live server (dolt_sql, with
# a USE prefix); on a proxied city it is the current scope through gc bd, whose
# own database is <db>. bd answers a multi-statement batch with a bare "OK", so
# QUERY must be a single statement. The timeout contract is dolt_sql's.
db_sql() {
  ds_db="$1"
  ds_query="$2"
  ds_tmo="${3:-120}"
  if [ "$proxied" = true ]; then
    scope_bd_bounded "$ds_tmo" sql --csv "$ds_query"
  else
    dolt_sql "USE \`$ds_db\`; $ds_query" "$ds_tmo"
  fi
}

# classify_count <db> <revrange> — emit the dolt_log commit count for a revision
# range (e.g. "remotes/origin/main..main" = commits on the remote-tracking ref
# not on the local branch). Returns non-zero when the range cannot be resolved —
# notably when the remote-tracking ref does not exist yet (Dolt errors
# "branch not found: remotes/..."), which the caller treats as a first push.
# Read-only; bounded by the metadata ceiling. Verified against Dolt 2.1.0:
#   dolt_log('A..B') counts commits reachable from B but not A.
classify_count() {
  cc_db="$1"
  cc_range="$2"
  cc_out=$(db_sql "$cc_db" "SELECT COUNT(*) AS n FROM dolt_log('$cc_range')") || return 1
  printf '%s\n' "$cc_out" | awk -F, 'NR == 2 { gsub(/^"|"$/, "", $1); print $1; exit }'
}

# ADR-0064 AC2. residual_backlog <db> <remote> <local-branch> <remote-branch> —
# re-fetch the remote tracking ref and emit how many local commits are STILL not
# on it. Prints the count (possibly 0) on stdout; returns 2 when the residual
# cannot be measured at all.
#
# Why this exists: `CALL DOLT_PUSH` returning 0 reports that *this push*
# succeeded, not that the store has nothing left to deliver. The 2026-08-04
# window trusted the push result, pushed once per store, and hq came out at ~2
# unpushed — so the window read as complete while the store still had no
# complete off-box copy. Measuring the post-push `ahead` count is the only
# statement of delivery that survives that. This is the same classify_count
# range the pre-push fast-forward check uses, re-run after the fact.
#
# An indeterminate result (rc 2) is deliberately NOT collapsed into "zero": a
# store whose residual cannot be read is exactly a store whose off-box copy
# cannot be asserted, and D3 requires that to be loud rather than absent.
# The re-fetch is cheap here by construction — the pre-push fetch already
# succeeded this run, so the remote blobset is spooled and the store is warm.
residual_backlog() {
  rb_db="$1"
  rb_remote="$2"
  rb_local="$3"
  rb_remote_branch="$4"
  db_sql "$rb_db" "CALL DOLT_FETCH('$rb_remote', '$rb_remote_branch')" "$fetch_timeout" \
    >/dev/null 2>&1 || return 2
  rb_ahead=$(classify_count "$rb_db" "remotes/$rb_remote/$rb_remote_branch..$rb_local") || return 2
  case "$rb_ahead" in
    ''|*[!0-9]*) return 2 ;;
  esac
  printf '%s\n' "$rb_ahead"
}

# select_remote <db> <pairs> — apply the remote-selection policy (see the
# "Remote resolution" header doc) over newline-separated "name|url" candidate
# pairs and emit the winner as "name|url". Emits nothing for zero candidates,
# or the literal token "AMBIGUOUS" when no candidate is local and no override
# was given — regardless of how many candidates there are, including exactly
# one: a sole remote is not auto-selected unless it is local. Never depends
# on the input's row order: candidates are sorted by name (under LC_ALL=C, so
# the winner is identical on every host, not merely stable per-locale) before
# any policy rule is applied. Returns 1 (with its own stderr message) only when
# GC_DOLT_REMOTE_<DB> is set but names a remote that is not among the
# candidates.
select_remote() {
  sr_db="$1"
  sr_pairs="$2"
  [ -z "$sr_pairs" ] && return 0

  sr_sorted=$(printf '%s\n' "$sr_pairs" | LC_ALL=C sort -t'|' -k1,1)

  sr_override=$(remote_env_value "$sr_db") || return 1
  if [ -n "$sr_override" ]; then
    sr_match=$(printf '%s\n' "$sr_sorted" | awk -F'|' -v want="$sr_override" '$1 == want {print; exit}')
    if [ -z "$sr_match" ]; then
      echo "  $sr_db: ERROR: GC_DOLT_REMOTE override '$sr_override' does not match any configured remote" >&2
      return 1
    fi
    printf '%s\n' "$sr_match"
    return 0
  fi

  sr_local=$(printf '%s\n' "$sr_sorted" | awk -F'|' '$2 ~ /^file:\/\// {print; exit}')
  if [ -n "$sr_local" ]; then
    printf '%s\n' "$sr_local"
    return 0
  fi

  printf 'AMBIGUOUS\n'
  return 0
}

# find_remote_sql <db> — query all configured remotes over SQL and resolve
# the one to sync against via select_remote. ORDER BY name keeps the raw
# query itself deterministic; select_remote re-sorts independently so
# correctness never relies on the server actually honoring it. Returns 1 when
# the query itself fails (and reports that), and 2 when select_remote refuses
# — it has already printed its own, more specific reason.
find_remote_sql() {
  db="$1"
  remote_csv=$(db_sql "$db" "SELECT name, url FROM dolt_remotes ORDER BY name") || {
    echo "  $db: ERROR: failed to query remotes" >&2
    return 1
  }
  pairs=$(printf '%s\n' "$remote_csv" | awk -F, 'NR > 1 && $1 != "" {print $1 "|" $2}')
  # 2 = select_remote already printed a specific policy refusal; 1 = lookup failed.
  select_remote "$db" "$pairs" || return 2
}

# resolve_refspec_sql <db> — emit two lines: local-branch and remote-branch.
# Honors GC_DOLT_REFSPEC_<DB> first, then falls back to active_branch() over SQL,
# then to 'main' if both fail.
resolve_refspec_sql() {
  db="$1"
  if ! valid_database_name "$db"; then
    echo "  $db: ERROR: invalid database name" >&2
    return 1
  fi
  override=$(refspec_env_value "$db") || return 1
  if [ -n "$override" ]; then
    parts=$(refspec_parts "$override") || {
      echo "  $db: ERROR: invalid refspec override: $override" >&2
      return 1
    }
    printf '%s\n' "$parts"
    return 0
  fi
  if active_csv=$(db_sql "$db" "SELECT active_branch()" 2>/dev/null); then
    active=$(printf '%s\n' "$active_csv" | awk 'NR > 1 && $0 != "" {gsub(/^"|"$/, ""); print; exit}')
    if [ -n "$active" ] && valid_branch_name "$active"; then
      printf '%s\n%s\n' "$active" "$active"
      return 0
    fi
  fi
  warn_refspec_fallback "$db"
  printf 'main\nmain\n'
}

# resolve_refspec_cli <db-dir> <db-name> — same as resolve_refspec_sql, but
# resolves the active branch from repo_state.json when the SQL server is down.
repo_state_active_branch() {
  awk '
    function emit(line) {
      sub(/.*"head"[[:space:]]*:[[:space:]]*"refs\/heads\//, "", line)
      sub(/".*/, "", line)
      print line
      exit
    }
    {
      line = $0
      if (depth == 1 && line ~ /^[[:space:]]*"head"[[:space:]]*:[[:space:]]*"refs\/heads\//) {
        emit(line)
      }
      if (depth == 0 && line ~ /^[[:space:]]*\{[[:space:]]*"head"[[:space:]]*:[[:space:]]*"refs\/heads\//) {
        emit(line)
      }
      opens = gsub(/\{/, "{", line)
      closes = gsub(/\}/, "}", line)
      depth += opens - closes
      if (depth < 0) {
        depth = 0
      }
    }
  ' "$1"
}

resolve_refspec_cli() {
  d="$1"
  db="$2"
  if ! valid_database_name "$db"; then
    echo "  $db: ERROR: invalid database name" >&2
    return 1
  fi
  override=$(refspec_env_value "$db") || return 1
  if [ -n "$override" ]; then
    parts=$(refspec_parts "$override") || {
      echo "  $db: ERROR: invalid refspec override: $override" >&2
      return 1
    }
    printf '%s\n' "$parts"
    return 0
  fi
  state="$d/.dolt/repo_state.json"
  if [ -f "$state" ]; then
    head=$(repo_state_active_branch "$state" | head -1)
    if [ -n "$head" ] && valid_branch_name "$head"; then
      printf '%s\n%s\n' "$head" "$head"
      return 0
    fi
  fi
  warn_refspec_fallback "$db"
  printf 'main\nmain\n'
}

# listener_read_timeout_secs — the live managed Dolt listener's
# read_timeout_millis (the hard per-query kill deadline), in whole seconds.
# Read from the generated dolt-config.yaml (GC_DOLT_CONFIG_FILE, else the
# packs/dolt default under GC_CITY_PATH) rather than city.toml: the two
# diverge during a warming window, and cold-open classification (vp-9v6f9)
# must describe the server that is actually running, not operator intent.
# Falls back to the documented managed default (15) when the file is absent
# or unparseable — the generated config is optional in this script's
# environment.
listener_read_timeout_secs() {
  cfg="${GC_DOLT_CONFIG_FILE:-$GC_CITY_PATH/.gc/runtime/packs/dolt/dolt-config.yaml}"
  millis=$(sed -n 's/^[[:space:]]*read_timeout_millis:[[:space:]]*\([0-9][0-9]*\).*/\1/p' \
    "$cfg" 2>/dev/null | head -1)
  case "$millis" in
    ''|*[!0-9]*) echo 15 ;;
    *) echo $(( millis / 1000 )) ;;
  esac
}

# report_remote_skip DB REMOTE_PAIR — DB has no remote sync may push to by
# default (none configured, or only non-file:// ones and no
# GC_DOLT_REMOTE_<DB> override). Prints the skip and leaves its reason in
# last_skip_reason for the order outcome declaration.
report_remote_skip() {
  if [ "$2" = "AMBIGUOUS" ]; then
    last_skip_reason="no local remote; set GC_DOLT_REMOTE_$(db_env_key "$1" 2>/dev/null) to push to a non-local remote"
  else
    last_skip_reason="no remote"
  fi
  echo "  $1: skipped ($last_skip_reason)"
}

# Record a remote-policy skip for the shared order outcome.
record_remote_skip() {
  skip_count=$((skip_count + 1))
  skipped_summary="$skipped_summary$name ($last_skip_reason); "
  skipped_scopes="${skipped_scopes:+$skipped_scopes,}$(printf '{"scope":"%s","reason":"%s"}' "$name" "$last_skip_reason")"
}

# write_order_outcome declares the databases skipped for lack of a usable
# remote to the order runner (GC_ORDER_OUTCOME_FILE): skipped when every
# counted database was skipped, partial when others synced. Database names
# pass valid_database_name and reasons are fixed text, so neither needs JSON
# escaping.
write_order_outcome() {
  if [ -z "${GC_ORDER_OUTCOME_FILE:-}" ] || [ -z "$skipped_scopes" ]; then return 0; fi
  outcome_kind=partial
  outcome_reason="some databases were not synced to a remote"
  if [ "$skip_count" -eq "$total_count" ]; then
    outcome_kind=skipped
    outcome_reason="no database was synced to a remote"
  fi
  if ! printf '{"outcome":"%s","reason":"%s","scopes":[%s]}\n' \
    "$outcome_kind" "$outcome_reason" "$skipped_scopes" > "$GC_ORDER_OUTCOME_FILE"; then
    printf 'sync: unable to write order outcome declaration to %s\n' "$GC_ORDER_OUTCOME_FILE" >&2
    return 1
  fi
}

sync_database_sql() {
  name="$1"
  if ! valid_database_name "$name"; then
    echo "  $name: ERROR: invalid database name" >&2
    last_fail_reason="invalid database name"
    return 1
  fi

  remote_pair=$(find_remote_sql "$name") || {
    find_rc=$?
    if [ "$find_rc" -eq 2 ]; then
      last_fail_reason="remote selection refused"
    else
      last_fail_reason="failed to query remotes"
    fi
    return 1
  }
  if [ -z "$remote_pair" ] || [ "$remote_pair" = "AMBIGUOUS" ]; then
    # gc-6010 made "no remote to sync against" two distinct states: no remote
    # is configured at all, and remotes exist but none is local and no
    # GC_DOLT_REMOTE_<DB> override picked one (AMBIGUOUS). Both mean nothing
    # was pushed, so both take the ADR-0064 branch below; only the wording
    # differs.
    if [ "$remote_pair" = "AMBIGUOUS" ]; then
      no_remote_detail="no local remote; set GC_DOLT_REMOTE_$(db_env_key "$name" 2>/dev/null) to push to a non-local remote"
    else
      no_remote_detail="no remote"
    fi
    # ADR-0064 D3/AC4. Outside the delivery window this is a benign "nothing to
    # do". Inside it, a store with no remote to push to is the P0 condition
    # itself — it has no off-box copy and never will — so the window must not
    # exit 0 having quietly stepped over it. `.no-sync` remains the sanctioned
    # opt-out for genuinely local-only stores (scratch/test databases); this
    # branch is for a store that simply has no remote, which is indistinguishable
    # from a misconfigured real store.
    if [ "$drain" = true ]; then
      echo "  $name: NO REMOTE — no off-box copy is possible for this store ($no_remote_detail); configure a remote or mark it .no-sync" >&2
      undrained_stores="$undrained_stores $name"
      return 1
    fi
    report_remote_skip "$name" "$remote_pair"
    return 0
  fi
  remote_name=${remote_pair%%|*}
  remote_url=${remote_pair#*|}
  if ! valid_remote_name "$remote_name"; then
    echo "  $name: ERROR: invalid remote name: $remote_name" >&2
    last_fail_reason="invalid remote name: $remote_name"
    return 1
  fi

  refspec_pair=$(resolve_refspec_sql "$name") || { last_fail_reason="refspec resolution failed"; return 1; }
  local_branch=$(printf '%s\n' "$refspec_pair" | sed -n '1p')
  remote_branch=$(printf '%s\n' "$refspec_pair" | sed -n '2p')

  # gc-6ommo: fast-forward-only-or-refuse. Unless --force, fetch the remote and
  # classify local vs remotes/<remote>/<remote_branch>. Push only on a
  # fast-forward (ahead-only, or a first push where the remote branch does not
  # exist yet). behind / diverged refuse with an actionable status; a fetch
  # timeout or error skips WITHOUT pushing. A patrol never auto-merges (ZFC):
  # it surfaces state + the owning command and lets a human/agent reconcile.
  ff_decision="push"   # push | skip
  ff_status="force"    # human-readable classification (for dry-run / output)
  ff_rc=0              # return code when skipping
  if [ "$force" != true ]; then
    remote_tracking="remotes/$remote_name/$remote_branch"
    fetch_err_tmp=$(mktemp) || {
      echo "  $name: ERROR: cannot create temp file for fetch diagnostics" >&2
      last_fail_reason="cannot create temp file for fetch diagnostics"
      return 1
    }
    # Retry the fetch while the failure is transport-shaped (vp-q3kp). Two
    # outcomes end the loop early:
    #   * a first-push signal is not a failure, just a branch the remote does
    #     not have yet; a retry would spend round trips to learn the same thing
    #   * exit 124 means the client bound already burned fetch_timeout seconds;
    #     another attempt costs the same again and would starve the stores
    #     queued behind this one inside the order's own deadline
    # Everything else retries, including "Blob not found": it recurs across the
    # fleet's dolt.log on days when nothing is damaged (456 occurrences, 17
    # distinct hashes over 10+ days) and those attempts fail in seconds, so a
    # terminal branch would turn a transient into a guaranteed per-cycle skip.
    # A wall-shaped attempt retries too; the cold-open-wall classification
    # below runs on the last attempt, once the budget is spent.
    #
    # Retries also stop once the run's cumulative fetch time reaches
    # fetch_retry_budget, so a cold fleet cannot spend the order deadline on
    # retries and leave later stores unattempted.
    fetch_try=0
    fetch_timed_out=false
    fetch_budget_note=""
    while :; do
      fetch_try=$((fetch_try + 1))
      fetch_rc=0
      : > "$fetch_err_tmp"
      # Elapsed is per attempt: the wall classification reads the last one.
      fetch_start=$(date +%s)
      db_sql "$name" "CALL DOLT_FETCH('$remote_name', '$remote_branch')" "$fetch_timeout" \
        >/dev/null 2>"$fetch_err_tmp" || fetch_rc=$?
      fetch_elapsed=$(( $(date +%s) - fetch_start ))
      fetch_spent=$((fetch_spent + fetch_elapsed))
      [ "$fetch_rc" -eq 0 ] && break
      grep -q "no branches found in remote" "$fetch_err_tmp" 2>/dev/null && break
      grep -q "invalid ref spec" "$fetch_err_tmp" 2>/dev/null && break
      # A timed-out attempt: 124 from the client bound, 137 when timeout
      # --kill-after escalated to SIGKILL for a child that ignored SIGTERM, or
      # any failure that took the whole bound.
      if [ "$fetch_rc" -eq 124 ] || [ "$fetch_rc" -eq 137 ] || [ "$fetch_elapsed" -ge "$fetch_timeout" ]; then
        fetch_timed_out=true
        break
      fi
      [ "$fetch_try" -ge "$fetch_attempts" ] && break
      if [ "$fetch_spent" -ge "$fetch_retry_budget" ]; then
        fetch_budget_note="; run fetch-retry budget of ${fetch_retry_budget}s spent"
        break
      fi
      fetch_first_err=$(sed -n '1p' "$fetch_err_tmp")
      echo "  $name: fetch attempt $fetch_try/$fetch_attempts failed (exit $fetch_rc) after ${fetch_elapsed}s${fetch_first_err:+: $fetch_first_err} — retrying" >&2
      if [ "$fetch_retry_delay" -gt 0 ]; then
        sleep "$fetch_retry_delay"
        fetch_spent=$((fetch_spent + fetch_retry_delay))
      fi
    done
    if [ "$fetch_rc" -ne 0 ] && { grep -q "no branches found in remote" "$fetch_err_tmp" 2>/dev/null || grep -q "invalid ref spec" "$fetch_err_tmp" 2>/dev/null; }; then
      # The remote has no such branch: an empty remote ("no branches found in
      # remote") or a brand-new branch on a populated remote ("invalid ref
      # spec" — both verified on Dolt 2.1.0). The first push creates the branch
      # and is necessarily a fast-forward.
      ff_status="first-push"
      rm -f "$fetch_err_tmp"
    elif [ "$fetch_timed_out" = true ]; then
      rm -f "$fetch_err_tmp"
      echo "  $name: fetch timed out after ${fetch_timeout}s (exit $fetch_rc, attempt $fetch_try/$fetch_attempts) — skipped (NOT pushed)" >&2
      last_fail_reason="fetch timed out after ${fetch_timeout}s"
      return 1
    elif [ "$fetch_rc" -ne 0 ]; then
      # vp-9v6f9: classify by ELAPSED TIME against the live listener deadline,
      # not by matching an error string — the exact text at the wall is not
      # recorded in the evidence this classification is based on, and the
      # elapsed-time signature is the measured physics regardless of which
      # layer reports the kill. A store whose first-in-lifetime fetch must
      # spool its whole remote blobset (no server-side range read) is killed
      # by the listener's hard per-query read_timeout_millis. Threshold is 90%
      # of the live deadline: comfortably above fast-failure noise (e.g. a
      # corrupt remote, vp-catlj) and below the deadline itself.
      #
      # This runs post-budget (vp-q3kp): a wall-shaped attempt was retried like
      # any transport failure, because partial spool progress is kept across
      # attempts and most cold stores converge within the budget. A
      # wall-shaped LAST attempt means the store did not converge in this
      # run's attempts. The progress is kept, so the next cycle continues the
      # warm-up; the status says what happened this run, not that the store
      # cannot converge.
      #
      # A proxied scope's listener is bd's, which gc's dolt-config.yaml does
      # not describe, and its elapsed time includes the gc/bd start-up, so the
      # wall cannot be told apart there: report the failure as it is.
      deadline=""
      [ "$proxied" = true ] || deadline=$(listener_read_timeout_secs)
      if [ -n "$deadline" ] && [ "$fetch_elapsed" -ge $(( deadline * 9 / 10 )) ]; then
        rm -f "$fetch_err_tmp"
        echo "  $name: COLD-OPEN WALL — fetch killed at ${fetch_elapsed}s (listener deadline ${deadline}s); did not converge in $fetch_try attempt(s) this run; the next cycle continues the warm-up${fetch_budget_note} — skipped (NOT pushed)" >&2
        cold_wall_stores="$cold_wall_stores $name"
        last_fail_reason="cold-open wall: fetch killed at ${fetch_elapsed}s"
        return 1
      fi
      # Report the attempts spent: "failed once" and "failed every time the
      # budget allowed" are different operator signals.
      echo "  $name: fetch failed (exit $fetch_rc) after $fetch_try attempts, last after ${fetch_elapsed}s${deadline:+ (listener deadline ${deadline}s)}${fetch_budget_note} — skipped (NOT pushed)" >&2
      if [ -s "$fetch_err_tmp" ]; then
        while IFS= read -r line || [ -n "$line" ]; do
          printf '  %s: %s\n' "$name" "$line" >&2
        done < "$fetch_err_tmp"
      fi
      rm -f "$fetch_err_tmp"
      last_fail_reason="fetch failed (exit $fetch_rc)"
      return 1
    else
      rm -f "$fetch_err_tmp"
      # Remote reachable and the branch exists (fetch succeeded) -> classify by
      # ancestry. BOTH range queries must succeed; if either fails, fail closed
      # (skip without pushing) rather than guessing a count and risking a push.
      if ahead=$(classify_count "$name" "$remote_tracking..$local_branch") &&
        behind=$(classify_count "$name" "$local_branch..$remote_tracking"); then
        [ -n "$ahead" ] || ahead=0
        [ -n "$behind" ] || behind=0
        # diverged returns non-zero (needs human action); behind alone is a
        # benign "nothing to push, pull needed" state and returns success.
        if [ "$ahead" = 0 ] && [ "$behind" = 0 ]; then
          ff_decision="skip"; ff_status="up-to-date"; ff_rc=0
        elif [ "$behind" = 0 ]; then
          ff_status="ahead $ahead"
        elif [ "$ahead" = 0 ]; then
          ff_decision="skip"; ff_status="behind $behind"; ff_rc=0
        else
          ff_decision="skip"; ff_status="diverged ($ahead ahead / $behind behind)"; ff_rc=1
        fi
      else
        ff_decision="skip"; ff_status="classify failed"; ff_rc=1
      fi
    fi
  fi

  if [ "$dry_run" = true ]; then
    if [ "$ff_decision" = "skip" ]; then
      echo "  $name: would skip $local_branch -> $remote_name:$remote_branch ($remote_url) [$ff_status]"
      last_fail_reason="$ff_status"
      return "$ff_rc"
    elif [ "$force" = true ]; then
      echo "  $name: would force-push $local_branch -> $remote_name:$remote_branch ($remote_url)"
      return 0
    else
      echo "  $name: would push $local_branch -> $remote_name:$remote_branch ($remote_url) [$ff_status]"
      return 0
    fi
  fi

  if [ "$ff_decision" = "skip" ]; then
    case "$ff_status" in
      up-to-date) echo "  $name: up-to-date with $remote_name:$remote_branch" ;;
      behind*)    echo "  $name: $ff_status — pull needed (gc dolt pull)" ;;
      diverged*)  echo "  $name: $ff_status — manual reconcile" >&2 ;;
      *)          echo "  $name: skipped [$ff_status]" ;;
    esac
    last_fail_reason="$ff_status"
    return "$ff_rc"
  fi

  if [ "$local_branch" = "$remote_branch" ]; then
    refspec_arg="$local_branch"
  else
    refspec_arg="$local_branch:$remote_branch"
  fi

  # Tag the push so an orphaned server-side CALL DOLT_PUSH (client bound fired,
  # or the order was cancelled mid-push) can be reaped precisely — Dolt
  # preserves the comment in processlist.info. See reap_dolt_push_by_tag.
  push_tag=$(dolt_push_tag "$name")
  if [ "$force" = true ]; then
    push_query="CALL DOLT_PUSH('--force', '--set-upstream', '$remote_name', '$refspec_arg') /* $push_tag */"
  else
    push_query="CALL DOLT_PUSH('$remote_name', '$refspec_arg') /* $push_tag */"
  fi
  # ADR-0064 D1 step 2. Push, then in --drain mode VERIFY the store actually
  # reached a zero backlog and re-push while it has not. Bounded by
  # drain_attempts: on a quiesced city the residual converges in a round or two,
  # and a store that will not converge must be reported rather than retried
  # forever while the city waits to be admitted.
  #
  # Only the SUCCESSFUL-push branch loops. A hard push failure keeps its
  # existing single-shot semantics and returns immediately: retrying a push that
  # errored is a different decision with its own failure modes (it is what
  # PR #515's retry loop covers). The cold-open wall is a fetch condition,
  # already retried by the pre-push fetch budget above.
  push_round=0
  while : ; do
    push_round=$((push_round + 1))
    push_rc=0
    # Guard mktemp: under `set -e` a bare `$(mktemp)` failure (unwritable or
    # exhausted TMPDIR) would abort the whole multi-db sync run with an opaque
    # error — itself the swallowed/opaque-failure class this command set out to
    # eliminate. Degrade to a per-db error so the loop reports this db and moves
    # on rather than killing the run.
    push_err_tmp=$(mktemp) || {
      echo "  $name: ERROR: cannot create temp file for push diagnostics" >&2
      last_fail_reason="cannot create temp file for push diagnostics"
      return 1
    }
    # Route push under push_timeout (not dolt_sql's 120s metadata ceiling) and
    # capture stderr so the underlying dolt diagnostic survives, preserving the
    # real exit code via `|| push_rc=$?`.
    db_sql "$name" "$push_query" "$push_timeout" >/dev/null 2>"$push_err_tmp" || push_rc=$?

    if [ "$push_rc" -eq 0 ]; then
      rm -f "$push_err_tmp"
      # Outside the delivery window keep the pre-existing semantics exactly: no
      # extra fetch, no extra output. The verification costs a round trip per
      # store and, on a store that is cold for this server lifetime, that fetch
      # is itself liable to hit the listener wall — so making the routine patrol
      # pay for it would add both latency and false "unverified" noise to a path
      # that is not trying to make a durability claim.
      if [ "$drain" != true ]; then
        echo "  $name: pushed $local_branch -> $remote_name:$remote_branch ($remote_url)"
        return 0
      fi

      residual_rc=0
      residual=$(residual_backlog "$name" "$remote_name" "$local_branch" "$remote_branch") || residual_rc=$?
      if [ "$residual_rc" -ne 0 ]; then
        echo "  $name: pushed $local_branch -> $remote_name:$remote_branch ($remote_url)"
        echo "  $name: DELIVERY UNVERIFIED — push reported success but the residual backlog could not be measured; this store's off-box copy cannot be asserted" >&2
        undrained_stores="$undrained_stores $name"
        return 1
      fi
      if [ "$residual" -eq 0 ]; then
        echo "  $name: pushed $local_branch -> $remote_name:$remote_branch ($remote_url) [backlog 0, verified]"
        return 0
      fi
      if [ "$push_round" -lt "$drain_attempts" ]; then
        echo "  $name: pushed, $residual commit(s) still undelivered — re-pushing (round $push_round/$drain_attempts)"
        continue
      fi
      echo "  $name: BACKLOG NOT DRAINED — $residual commit(s) still undelivered after $drain_attempts push round(s); this store has NO complete off-box copy" >&2
      undrained_stores="$undrained_stores $name"
      return 1
    fi

    if [ "$push_rc" -eq 124 ]; then
      # Exit 124 is overloaded: a real wall-clock timeout (run_bounded via
      # timeout/gtimeout, runtime.sh) AND the no-mechanism fall-through where
      # neither timeout/gtimeout nor python3 exists and dolt never ran. A
      # SIGKILLed client leaves no stderr; the no-mechanism path leaves the
      # "cannot run bounded command" marker, so the stderr replay below
      # disambiguates the two at zero extra mechanism.
      echo "  $name: TIMEOUT after ${push_timeout}s — push manually or increase timeout (GC_DOLT_SYNC_PUSH_TIMEOUT_SECS)" >&2
      last_fail_reason="TIMEOUT after ${push_timeout}s"
      # The client bound killed our dolt client, but the server-side push keeps
      # running orphaned — reap this run's tagged push so it stops contending on
      # the shared server (vc-ewyro). Short-bounded; never blocks the patrol.
      # Proxied: the orphan lives in bd's Dolt child, which gc does not manage.
      [ "$proxied" != true ] && reap_dolt_push_by_tag "$push_tag"
    else
      echo "  $name: ERROR: push failed (exit $push_rc)" >&2
      # Feed the end-of-run summary (failed_summary) the same way the CLI push
      # path does. Without this the drain loop's failures reach the summary as
      # "unknown error", which is the whole point of the ga-g514cl gate.
      last_fail_reason="push failed (exit $push_rc)"
    fi

    # Replay the captured dolt stderr, prefixed with the db name for scannable
    # multi-db output. Safe to emit unfiltered (RB6): the password reaches dolt via
    # the DOLT_CLI_PASSWORD env var (see dolt_sql), never as an argv flag, so
    # dolt's own stderr cannot echo it back. The -s guard skips an empty capture so
    # no spurious blank line is emitted.
    if [ -s "$push_err_tmp" ]; then
      # `|| [ -n "$line" ]` flushes a final line that lacks a trailing newline:
      # POSIX `read` returns non-zero at an unterminated EOF, so a terse
      # newline-less dolt diagnostic (e.g. a SIGKILL-truncated `fatal: ...`) would
      # otherwise be captured but never replayed — re-introducing the swallowed
      # failure this command set out to surface.
      while IFS= read -r line || [ -n "$line" ]; do
        printf '  %s: %s\n' "$name" "$line" >&2
      done < "$push_err_tmp"
    fi
    rm -f "$push_err_tmp"
    # A push that failed outright is also a store with no complete off-box copy
    # for this window, so name it in the drain summary rather than letting the
    # per-store line scroll past. The generic exit_code=1 already fails the run;
    # this makes WHICH store failed survive into the end-of-run block (D3).
    if [ "$drain" = true ]; then
      undrained_stores="$undrained_stores $name"
    fi
    return 1
  done
}

# remotes_json_pairs <remotes.json path> — emit newline-separated "name|url"
# pairs from a Dolt CLI remotes.json. Requires name and url to appear
# adjacent as "name":"...","url":"..." (the compact shape this parser
# requires; the same pattern `pull/run.sh` uses); an entry that doesn't match
# this shape is skipped rather than guessed at.
remotes_json_pairs() {
  [ -f "$1" ] || return 0
  grep -o '"name":"[^"]*","url":"[^"]*"' "$1" 2>/dev/null |
    sed 's/"name":"//;s/","url":"/|/;s/"$//'
}

sync_database_cli() {
  d="$1"
  name="$2"
  if ! valid_database_name "$name"; then
    echo "  $name: ERROR: invalid database name" >&2
    return 1
  fi

  # Check for remote.
  pairs=$(remotes_json_pairs "$d/.dolt/remotes.json")
  remote_pair=$(select_remote "$name" "$pairs") || {
    last_fail_reason="remote selection refused"
    return 1
  }
  if [ -z "$remote_pair" ] || [ "$remote_pair" = "AMBIGUOUS" ]; then
    report_remote_skip "$name" "$remote_pair"
    return 0
  fi
  remote_name=${remote_pair%%|*}
  remote=${remote_pair#*|}

  if ! valid_remote_name "$remote_name"; then
    echo "  $name: ERROR: invalid remote name: $remote_name" >&2
    last_fail_reason="invalid remote name: $remote_name"
    return 1
  fi

  refspec_pair=$(resolve_refspec_cli "$d" "$name") || { last_fail_reason="refspec resolution failed"; return 1; }
  local_branch=$(printf '%s\n' "$refspec_pair" | sed -n '1p')
  remote_branch=$(printf '%s\n' "$refspec_pair" | sed -n '2p')

  if [ "$dry_run" = true ]; then
    echo "  $name: would push $local_branch -> $remote_name:$remote_branch ($remote)"
    return 0
  fi

  if [ "$local_branch" = "$remote_branch" ]; then
    refspec_arg="$local_branch"
  else
    refspec_arg="$local_branch:$remote_branch"
  fi

  # Capture the real exit code via `|| cli_rc=$?` on each branch BEFORE the
  # success test — a post-`if` `$?` would read the compound's 0 and silently lose
  # the failure code. `2>&1` is preserved so dolt's stderr still reaches the
  # terminal (CLI mode has no wall-clock ceiling; exit 124 cannot occur here).
  cli_rc=0
  if [ "$force" = true ]; then
    (cd "$d" && dolt push --force --set-upstream "$remote_name" "$refspec_arg" 2>&1) || cli_rc=$?
  else
    (cd "$d" && dolt push "$remote_name" "$refspec_arg" 2>&1) || cli_rc=$?
  fi

  if [ "$cli_rc" -eq 0 ]; then
    echo "  $name: pushed $local_branch -> $remote_name:$remote_branch ($remote)"
    return 0
  fi

  echo "  $name: ERROR: push failed (exit $cli_rc)" >&2
  last_fail_reason="push failed (exit $cli_rc)"
  return 1
}

# record_failure <label> <reason> — count one failed database or scope for the
# exit code and the closing summary line.
record_failure() {
  exit_code=1
  fail_count=$((fail_count + 1))
  failed_summary="$failed_summary$1 ($2); "
}

# replay_prefixed <label> <file> — copy a captured stderr file to stderr, each
# line prefixed with the label. `|| [ -n "$line" ]` keeps a final line that
# lacks a trailing newline.
replay_prefixed() {
  [ -s "$2" ] || return 0
  while IFS= read -r line || [ -n "$line" ]; do
    printf '  %s: %s\n' "$1" "$line" >&2
  done < "$2"
}

# proxied_scope_specs — emit one "<rig>|<path>" line per bead scope to sync on a
# proxied city: first the city ("|<city path>"), then each rig gc reports that
# is neither the HQ entry (the city scope again) nor suspended. Returns 1 when
# rig discovery fails, after emitting the city line.
proxied_scope_specs() {
  printf '|%s\n' "$GC_CITY_PATH"
  ps_rigs=$(cd "$GC_CITY_PATH" && run_bounded "$GC_DOLT_RIG_LIST_TIMEOUT_SECS" gc rig list --json 2>/dev/null) || return 1
  printf '%s\n' "$ps_rigs" |
    jq -r '.rigs[]? | select((.hq // false) == false and (.suspended // false) == false) | "\(.name)|\(.path // "")"' || return 1
}

# sync_proxied_scopes — sync each proxied bead scope's database through gc bd.
# A scope gc refuses as not bd-backed (a file or exec provider) has nothing to
# push and is skipped; an unreachable scope fails. Two scopes that resolve to
# the same database push it once.
sync_proxied_scopes() {
  if ! command -v jq >/dev/null 2>&1; then
    echo "gc dolt sync: jq is required to enumerate proxied bead scopes" >&2
    exit 1
  fi
  ps_specs_rc=0
  ps_specs=$(proxied_scope_specs) || ps_specs_rc=$?
  if [ "$ps_specs_rc" -ne 0 ]; then
    echo "  ERROR: gc rig list failed; only the city scope is synced" >&2
    total_count=$((total_count + 1))
    record_failure "rigs" "gc rig list failed"
  fi
  ps_visited=" "
  while IFS= read -r ps_spec; do
    [ -n "$ps_spec" ] || continue
    SCOPE_RIG=${ps_spec%%|*}
    ps_path=${ps_spec#*|}
    ps_label="city"
    [ -n "$SCOPE_RIG" ] && ps_label="rig:$SCOPE_RIG"

    # A scope whose metadata already names a .no-sync database is skipped
    # without a bd call, so an idle proxy and its Dolt child stay asleep.
    if [ -n "$ps_path" ]; then
      pre_db=$(proxied_metadata_field "$ps_path/.beads/metadata.json" dolt_database)
      if [ -n "$pre_db" ] && valid_database_name "$pre_db" && [ -f "$ps_path/.beads/dolt/$pre_db/.no-sync" ]; then
        [ -n "$db_filter" ] && [ "$pre_db" != "$db_filter" ] && continue
        echo "  $pre_db: skipped (.no-sync)"
        continue
      fi
    fi

    ps_err=$(mktemp) || {
      echo "  $ps_label: ERROR: cannot create temp file for scope diagnostics" >&2
      total_count=$((total_count + 1))
      record_failure "$ps_label" "cannot create temp file for scope diagnostics"
      continue
    }
    ps_rc=0
    ps_db_csv=$(scope_bd_bounded 120 sql --csv "SELECT DATABASE()" 2>"$ps_err") || ps_rc=$?
    if [ "$ps_rc" -ne 0 ]; then
      if grep -q "only supported for bd-backed beads providers" "$ps_err" 2>/dev/null; then
        echo "  $ps_label: skipped (not a bd bead store)"
        rm -f "$ps_err"
        continue
      fi
      echo "  $ps_label: ERROR: bead store unreachable (exit $ps_rc)" >&2
      replay_prefixed "$ps_label" "$ps_err"
      rm -f "$ps_err"
      total_count=$((total_count + 1))
      record_failure "$ps_label" "bead store unreachable"
      continue
    fi
    rm -f "$ps_err"
    name=$(printf '%s\n' "$ps_db_csv" | tr -d '\r' | awk 'NF { last = $0 } END { gsub(/^"|"$/, "", last); print last }')
    if ! valid_database_name "$name"; then
      echo "  $ps_label: ERROR: bd reported an unusable database name: $name" >&2
      total_count=$((total_count + 1))
      record_failure "$ps_label" "unusable database name"
      continue
    fi
    [ -n "$db_filter" ] && [ "$name" != "$db_filter" ] && continue
    case "$ps_visited" in *" $name "*) echo "  $ps_label: $name already synced via an earlier scope"; continue ;; esac
    ps_visited="$ps_visited$name "
    if [ -n "$ps_path" ] && [ -f "$ps_path/.beads/dolt/$name/.no-sync" ]; then
      echo "  $name: skipped (.no-sync)"
      continue
    fi

    total_count=$((total_count + 1))
    last_fail_reason=""
    last_skip_reason=""
    call_rc=0
    sync_database_sql "$name" || call_rc=$?
    if [ "$call_rc" -ne 0 ]; then
      record_failure "$name" "${last_fail_reason:-unknown error}"
    elif [ -n "$last_skip_reason" ]; then
      record_remote_skip
    fi
  done <<PROXIED_SCOPES
$ps_specs
PROXIED_SCOPES
  SCOPE_RIG=""
}

# Optional GC phase: purge closed ephemerals while server is still up.
if [ "$do_gc" = true ] && [ -d "$data_dir" ]; then
  for d in "$data_dir"/*/; do
    [ ! -d "$d/.dolt" ] && continue
    name="$(basename "$d")"
    case "$(printf '%s' "$name" | tr '[:upper:]' '[:lower:]')" in information_schema|mysql|dolt_cluster|performance_schema|sys|__gc_probe) continue ;; esac
    [ -n "$db_filter" ] && [ "$name" != "$db_filter" ] && continue
    beads_dir=""
    # Find the .beads directory for this database.
    while IFS= read -r route_file; do
      [ -f "$route_file" ] || continue
      if grep -q "\"$name\"" "$route_file" 2>/dev/null; then
        beads_dir="$(dirname "$route_file")"
        break
      fi
    done <<ROUTES_LIST
$(routes_files)
ROUTES_LIST
    if [ -n "$beads_dir" ]; then
      purge_args=""
      [ "$dry_run" = true ] && purge_args="--dry-run"
      purged=$(BEADS_DIR="$beads_dir" bd purge $purge_args 2>/dev/null | grep -c "purged" || true)
      [ "$purged" -gt 0 ] && echo "Purged $purged ephemeral bead(s) from $name"
    fi
  done
fi

# Sync each database.
exit_code=0
fail_count=0
total_count=0
failed_summary=""
skip_count=0
skipped_summary=""
skipped_scopes=""
server_running=false
# A bd-owned proxied city has no managed server: bd owns each scope's Dolt
# child, and sync reaches it through gc bd (sync_proxied_scopes).
[ "$proxied" != true ] && is_running && server_running=true

# ADR-0064 D3. --drain asserts a durability property, and only the SQL path can
# verify it: the residual re-classification runs through the live server. In CLI
# mode (server down) each store would be pushed unverified and the run would
# still exit 0 — a window that claims delivery it never checked, which is worse
# than no window at all because order.completed would then read as evidence of
# freshness. Refuse instead of degrading silently.
if [ "$drain" = true ] && [ "$proxied" != true ] && [ "$server_running" != true ]; then
  echo "gc dolt sync --drain: no managed Dolt server reachable on port ${GC_DOLT_PORT:-?}; the delivery window cannot verify a zero backlog without it" >&2
  exit 2
fi
# vp-9v6f9: every store name that hit a COLD-OPEN WALL this run, for the
# end-of-run backup-coverage summary below. Appended to directly by
# sync_database_sql (same shell, not a subshell — plain assignment persists).
cold_wall_stores=""
# ADR-0064 D3: every store this --drain run could not prove it drove to a zero
# backlog — undrainable residual, unmeasurable residual, outright push failure,
# or no remote at all. Same same-shell append discipline as cold_wall_stores.
undrained_stores=""

# Does this run have at least one database it will actually sync? Mirrors the
# selection filters of the sync loop below (.dolt present, not a system schema,
# matches --db, not .no-sync). A run whose databases are all excluded must not
# contact the server at all — "excluded from sync" means no server traffic on
# its behalf, not merely no push.
has_syncable_database() {
  [ -d "$data_dir" ] || return 1
  for _d in "$data_dir"/*/; do
    [ ! -d "$_d/.dolt" ] && continue
    _name="$(basename "$_d")"
    case "$(printf '%s' "$_name" | tr '[:upper:]' '[:lower:]')" in information_schema|mysql|dolt_cluster|performance_schema|sys|__gc_probe) continue ;; esac
    [ -n "$db_filter" ] && [ "$_name" != "$db_filter" ] && continue
    [ -f "$_d/.no-sync" ] && continue
    return 0
  done
  return 1
}

# Start-of-run sweep (vc-ewyro): reap any gc-managed push stranded on the shared
# server by a previous run that crashed or was cancelled mid-push — the dominant
# orphan path, where an order context-deadline SIGTERMs the script (its client
# bound never fires) while the server keeps running the push. Reaps by
# owner-pid liveness, so a concurrently-running sync/compact push is spared.
# Only meaningful in SQL/server mode; short-bounded and best-effort.
# Gated on there being real work: sweeping is maintenance for a run that is
# about to push, so a pure-skip run stays silent (ga-zf03v).
if [ "$server_running" = true ] && has_syncable_database; then
  reap_dead_owner_pushes
fi

if [ "$proxied" = true ]; then
  sync_proxied_scopes
elif [ -d "$data_dir" ]; then
  for d in "$data_dir"/*/; do
    [ ! -d "$d/.dolt" ] && continue
    name="$(basename "$d")"
    case "$(printf '%s' "$name" | tr '[:upper:]' '[:lower:]')" in information_schema|mysql|dolt_cluster|performance_schema|sys|__gc_probe) continue ;; esac
    [ -n "$db_filter" ] && [ "$name" != "$db_filter" ] && continue
    if [ -f "$d/.no-sync" ]; then
      echo "  $name: skipped (.no-sync)"
      continue
    fi

    total_count=$((total_count + 1))
    last_fail_reason=""
    last_skip_reason=""
    call_rc=0
    if [ "$server_running" = true ]; then
      sync_database_sql "$name" || call_rc=$?
    else
      sync_database_cli "$d" "$name" || call_rc=$?
    fi
    if [ "$call_rc" -ne 0 ]; then
      record_failure "$name" "${last_fail_reason:-unknown error}"
    elif [ -n "$last_skip_reason" ]; then
      record_remote_skip
    fi
  done
fi

# vp-9v6f9: an operator scanning per-database lines can miss a store this run
# could not push, buried among routine "up-to-date" output. It names this run
# only: the warm-up progress is kept and the next cycle continues it. Silent
# when the list is empty so a clean run stays quiet.
#
# The header line is exactly "NO OFF-BOX COPY:": deployment checks grep for
# that literal marker (voxist-city ADR-0064 AC6/AC7). The this-run qualifier
# goes on the next line so it never changes the marker.
if [ -n "$cold_wall_stores" ]; then
  echo ""
  echo "NO OFF-BOX COPY:"
  echo "(this run; the next cycle continues the warm-up)"
  for cw_store in $cold_wall_stores; do
    echo "  $cw_store"
  done
fi

# ADR-0064 D3 / AC4. The delivery window's whole claim is "every store reached a
# verified zero backlog". Anything short of that must be terminal, named, and
# non-zero — never a silent exit 0 that an order summary then records as a fresh
# backup. This is the failure shape vp-cblo produced for darc-backup ("skipping
# sweep exits 0 -> order.completed counts as fresh") and it must not recur here.
if [ "$drain" = true ] && [ -n "$undrained_stores" ]; then
  echo ""
  echo "BACKLOG NOT DRAINED:"
  for ud_store in $undrained_stores; do
    echo "  $ud_store"
  done
  echo "These stores have NO complete off-box copy for this server lifetime."
  exit_code=1
fi

if [ "$skip_count" -gt 0 ] && [ "$skip_count" -eq "$total_count" ]; then
  echo "sync: $skip_count/$total_count database(s) skipped, nothing synced: $skipped_summary" >&2
fi
# The order runner reads the declaration only from a run that exits 0; a
# failed run records order.failed from the failure summary below instead. An
# unwritable declaration fails the run rather than recording a skip as success.
if [ "$exit_code" -eq 0 ]; then
  write_order_outcome || exit 1
fi

# Positioned as the last line of output: an OrderFailed event built from this
# script's output (tailForOrderFailureEvent, cmd/gc/order_dispatch.go) keeps
# only a bounded tail, so this summary must survive that truncation window.
# Emitted AFTER the drain block above so a drain-only failure is counted too.
if [ "$exit_code" -ne 0 ]; then
  echo "sync: $fail_count/$total_count database(s) failed: $failed_summary" >&2
fi

exit $exit_code
