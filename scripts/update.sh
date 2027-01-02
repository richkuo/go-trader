#!/usr/bin/env bash

set -euo pipefail

THIS_SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
THIS_SCRIPT="${THIS_SCRIPT_DIR}/$(basename "${BASH_SOURCE[0]}")"
source "${THIS_SCRIPT_DIR}/update_helpers.sh"
orig_argv=("$@")

trim_space() {
    local value="$1"
    value="${value#"${value%%[![:space:]]*}"}"
    value="${value%"${value##*[![:space:]]}"}"
    printf '%s' "$value"
}

restart=0
restart_mode="$(trim_space "${RESTART_MODE:-systemd}")"
restart_mode=$(printf '%s' "$restart_mode" | tr '[:upper:]' '[:lower:]')
restart_uses_signal=0
update_all=0
clear_recovery=0
service_unit="$(trim_space "${GO_TRADER_SERVICE:-}")"
if [[ -z "$service_unit" ]]; then
    service_unit="go-trader"
fi
go_trader_pidfile="$(trim_space "${GO_TRADER_PIDFILE:-./go-trader.pid}")"
go_trader_run_sh="$(trim_space "${GO_TRADER_RUN_SH:-./run.sh}")"
rsync_from=""
tree_mutated=0
unit_sync_source_path=""
unit_sync_installed_path=""
unit_sync_backup_path=""
tree_owner=""
tree_owner_snapshot=""
owner_scope=""
probe_owner=""
uv_bin=""
uv_env=()
uv_sync_flags=(--no-dev)
build_export_tree=""
build_export_commit=""
egress_deployment=""
egress_staged=""
egress_switched=0
main_shell_pid="$BASHPID"
coordinator_active=0
coordinator_done=0
update_succeeded=0
mutation_started=0
snapshot_started=0
snapshot_ready=0
feed_cfg_live=""
feed_cfg_staged=""
feed_cfg_candidate=""
recovery_root=""
recovery_key=""
recovery_dir=""
update_lock_held=0
failure_reason=""
caught_signal=""
pre_pull_sha=""
prev_main_pid=""
prev_pid_was_alive=0
prev_running_version=""
pre_update_status_port=""
active_child_pid=""
declare -a tracked_child_pids=()
signal_wrapper_pid=""
proc_root="${GO_TRADER_PROC_ROOT:-/proc}"
all_child_pid=""
swap_stage="none"
unit_mutated=0
unit_reloaded=0
journal_mutated=0
cpu_dropin_mutated=0
cpu_dropin_path=""
egress_controller_mutated=0
egress_state_file=""
restart_attempted=0

while [[ $# -gt 0 ]]; do
    case "$1" in
        --restart)
            restart=1
            shift
            ;;
        --restart-mode)
            if [[ $# -lt 2 ]]; then
                echo "$1 requires systemd or signal" >&2
                exit 2
            fi
            restart_mode="$(printf '%s' "$(trim_space "$2")" | tr '[:upper:]' '[:lower:]')"
            shift 2
            ;;
        --restart-mode=*)
            restart_mode="$(printf '%s' "$(trim_space "${1#*=}")" | tr '[:upper:]' '[:lower:]')"
            shift
            ;;
        --all)
            update_all=1
            shift
            ;;
        --update-all-root)
            if [[ $# -lt 2 ]]; then
                echo "$1 requires a directory path" >&2
                exit 2
            fi
            shift 2
            ;;
        --update-all-root=*)
            shift
            ;;
        --rsync-from)
            if [[ $# -lt 2 ]]; then
                echo "$1 requires a source directory path" >&2
                exit 2
            fi
            rsync_from="$(trim_space "$2")"
            shift 2
            ;;
        --rsync-from=*)
            rsync_from="$(trim_space "${1#*=}")"
            shift
            ;;
        --unit|--service)
            if [[ $# -lt 2 ]]; then
                echo "$1 requires a systemd unit name" >&2
                exit 2
            fi
            unit_arg="$(trim_space "$2")"
            if [[ -z "$unit_arg" || "$unit_arg" == --* ]]; then
                echo "$1 requires a systemd unit name" >&2
                exit 2
            fi
            service_unit="$unit_arg"
            shift 2
            ;;
        --unit=*|--service=*)
            unit_arg="$(trim_space "${1#*=}")"
            if [[ -z "$unit_arg" || "$unit_arg" == --* ]]; then
                echo "${1%%=*} requires a systemd unit name" >&2
                exit 2
            fi
            service_unit="$unit_arg"
            shift
            ;;
        --clear-recovery)
            clear_recovery=1
            shift
            ;;
        -h|--help)
            echo "Usage: $0 [--restart] [--restart-mode systemd|signal] [--unit <systemd-unit>]"
            echo "       $0 [--restart] [--service <systemd-unit>]"
            echo "       $0 [--rsync-from <source-dir>] [--restart] ..."
            echo "       $0 --all [--restart] [--restart-mode systemd|signal] [--update-all-root <dir>] [...]"
            echo "       $0 --clear-recovery"
            echo "  --rsync-from <dir>  rsync code from a source clone into this deployment (skips git pull;"
            echo "                      hardcoded exclusions protect .env, config, state DB, venv, binaries)."
            echo "  --clear-recovery    move an incomplete recovery snapshot aside to <key>.cleared-<UTC> and"
            echo "                      remove the incomplete-recovery marker blocking updates of this tree."
            echo "  --all               update+restart every deployment. Batch = union of ACTIVE go-trader"
            echo "                      systemd units' WorkingDirectory (layout-independent), ENABLED units whose"
            echo "                      --config sets role=feed, and the <root>/go-trader-*/ glob. A stopped or"
            echo "                      failed enabled feed is updated and started. Scheduler discovery is"
            echo "                      active-only, so it never starts a stopped/failed scheduler; the glob"
            echo "                      still restarts anything under <root>."
            echo "                      Deployments whose config sets role=feed run first, then schedulers."
            echo "                      A glob dir with no discovered unit maps to an active go-trader@<name>, or an"
            echo "                      enabled role=feed one, whose WorkingDirectory is the dir."
            echo "                      --update-all-root pins the glob root."
            echo "                      Before each child starts, a read-only restart-route check runs in that"
            echo "                      deployment's context. A dir whose route is proven unable to restart (a"
            echo "                      not-found unit with no fragment path and no signal pidfile, no /proc, or a"
            echo "                      missing wrapper outside the tree) is skipped with a WARNING and nothing in"
            echo "                      it changes. An uncertain result (no systemctl, a failed or unreadable probe,"
            echo "                      a masked or other load state, a wrapper the transfer may supply) continues."
            echo "                      Exit status: non-zero when any child fails or no dir was updated; skipped"
            echo "                      dirs alone do not fail the batch."
            echo "  With --all + systemd: each child resolves GO_TRADER_SERVICE from the active unit that owns"
            echo "                      that deployment's WorkingDirectory (per-dir systemd lookup). Parent"
            echo "                      --unit / --service / GO_TRADER_SERVICE is overridden when a per-dir"
            echo "                      unit exists; if no active unit owns a dir, the parent's service_unit"
            echo "                      is used and a warning is logged."
            echo "  With --restart in systemd mode the shipped unit file for the resolved unit is installed"
            echo "                      over the loaded one when they differ (previous kept as <unit>.prev) and"
            echo "                      systemd is reloaded before the restart. Drop-ins under <unit>.d/ are never"
            echo "                      touched; a unit loaded from outside /etc/systemd/system stops the update."
            echo "  RESTART=1 env var also enables restart."
            echo "  RESTART_MODE=signal requires Linux, GO_TRADER_RUN_SH, GO_TRADER_PIDFILE (see #766)."
            echo "  systemd mode falls back to signal when the unit is not found (systemctl exit 5)."
            echo "  With restart enabled, an update whose restart route is proven unable to succeed fails in"
            echo "  preflight before the recovery lock, snapshot, transfer, dependency sync or build."
            echo "  A blocking incomplete-recovery marker on such a tree is reported first and fails the run."
            echo "  Relative GO_TRADER_PIDFILE, GO_TRADER_RUN_SH and GO_TRADER_PROC_ROOT resolve from the"
            echo "  deployment root."
            echo ""
            echo "Env overrides:"
            echo "  GO_TRADER_SERVICE=<unit>   systemd unit (default: go-trader; systemd mode only)"
            echo "  GO_TRADER_RUN_SH=<path>    wrapper to respawn (default: ./run.sh; signal mode)"
            echo "  GO_TRADER_PIDFILE=<path>   pidfile written by wrapper (default: ./go-trader.pid)"
            echo "  GO_TRADER_SIGNAL_LOG=<path> append stdout/stderr from wrapper (default: ./go-trader-signal.log)"
            echo "  GO_TRADER_UPDATE_ALL_ROOT=<dir>  pin --all to the <dir>/go-trader-*/ glob (skips systemd auto-discovery; default: parent of this repo)"
            echo "  STATUS_PORT=<n>            override /health port (default: read from config, else 8099)"
            echo "  ACTIVE_TIMEOUT=<sec>       systemd is-active or signal SIGTERM wait (default: 30)"
            echo "  HEALTH_TIMEOUT=<sec>       /health version-match poll timeout (default: 60); the new version also gets"
            echo "                      the measured seconds of the probe phase, because it answers after the same checks"
            echo ""
            echo "Go is resolved from: PATH, then /opt/homebrew/bin/go, then /usr/local/go/bin/go"
            exit 0
            ;;
        *)
            echo "unknown arg: $1" >&2
            exit 2
            ;;
    esac
done
if [[ "${RESTART:-0}" == "1" ]]; then
    restart=1
fi

case "$restart_mode" in
    systemd|signal) ;;
    *)
        echo "invalid --restart-mode / RESTART_MODE=$restart_mode (expected systemd or signal)" >&2
        exit 2
        ;;
esac

if [[ "$update_all" == "1" && "$restart" != "1" ]]; then
    echo "--all requires --restart (each instance is restarted after swap)" >&2
    exit 2
fi

if [[ -n "$rsync_from" && ( "$rsync_from" == --* || ! -d "$rsync_from" ) ]]; then
    echo "--rsync-from requires an existing source directory (got: ${rsync_from:-<empty>})" >&2
    exit 2
fi

if [[ "$clear_recovery" == "1" && ( "$update_all" == "1" || "$restart" == "1" || -n "$rsync_from" ) ]]; then
    echo "--clear-recovery cannot be combined with --all, --restart, or --rsync-from" >&2
    exit 2
fi

active_timeout="${ACTIVE_TIMEOUT:-30}"
health_timeout="${HEALTH_TIMEOUT:-60}"
signal_log_out="${GO_TRADER_SIGNAL_LOG:-./go-trader-signal.log}"

phase_name=""
phase_start=0
begin_phase() {
    phase_name="$1"
    phase_start=$SECONDS
    echo "[update] phase: $phase_name"
}
end_phase() {
    local elapsed=$((SECONDS - phase_start))
    echo "[update] phase: $phase_name done (${elapsed}s)"
}
fail() {
    local msg="$*"
    echo "[update] FAIL phase=$phase_name: $msg" >&2
    if [[ "$BASHPID" == "$main_shell_pid" ]]; then
        failure_reason="phase=$phase_name: $msg"
    elif [[ -n "$recovery_dir" && -d "$recovery_dir" ]]; then
        printf 'phase=%s: %s\n' "$phase_name" "$msg" >"$recovery_dir/subshell_failure_reason" 2>/dev/null || true
    fi
    exit 1
}

run_tracked_child() {
    "$@" &
    active_child_pid=$!
    tracked_child_pids+=("$active_child_pid")
    local rc=0
    wait "$active_child_pid" || rc=$?
    active_child_pid=""
    return "$rc"
}

collect_descendant_pids() {
    local parent_pid="$1" child_pid
    [[ -n "$parent_pid" ]] || return 0
    if command -v pgrep >/dev/null 2>&1; then
        while IFS= read -r child_pid; do
            [[ -n "$child_pid" ]] || continue
            [[ -n "$signal_wrapper_pid" && "$child_pid" == "$signal_wrapper_pid" ]] && continue
            collect_descendant_pids "$child_pid"
            printf '%s\n' "$child_pid"
        done < <(pgrep -P "$parent_pid" 2>/dev/null || true)
    fi
}

stop_update_children() {
    local -a roots=() pids_to_stop=()
    local tpid dpid p seen=" "
    [[ -n "$active_child_pid" ]] && roots+=("$active_child_pid")
    for tpid in ${tracked_child_pids[@]+"${tracked_child_pids[@]}"}; do
        [[ -n "$tpid" ]] && roots+=("$tpid")
    done
    for tpid in ${roots[@]+"${roots[@]}"}; do
        [[ -n "$signal_wrapper_pid" && "$tpid" == "$signal_wrapper_pid" ]] && continue
        while IFS= read -r dpid; do
            [[ -n "$dpid" ]] || continue
            if [[ "$seen" != *" $dpid "* ]]; then
                seen="${seen}${dpid} "
                pids_to_stop+=("$dpid")
            fi
        done < <(collect_descendant_pids "$tpid")
        if kill -0 "$tpid" 2>/dev/null && [[ "$seen" != *" $tpid "* ]]; then
            seen="${seen}${tpid} "
            pids_to_stop+=("$tpid")
        fi
    done
    for p in ${pids_to_stop[@]+"${pids_to_stop[@]}"}; do
        kill -TERM "$p" 2>/dev/null || true
    done
    local i still_alive=0
    for i in $(seq 1 20); do
        still_alive=0
        for p in ${pids_to_stop[@]+"${pids_to_stop[@]}"}; do
            if kill -0 "$p" 2>/dev/null; then
                still_alive=1
                break
            fi
        done
        [[ "$still_alive" == "0" ]] && break
        sleep 0.1
    done
    if [[ "$still_alive" == "1" ]]; then
        for p in ${pids_to_stop[@]+"${pids_to_stop[@]}"}; do
            kill -KILL "$p" 2>/dev/null || true
        done
    fi
    if [[ -n "$active_child_pid" ]]; then
        wait "$active_child_pid" 2>/dev/null || true
    fi
    active_child_pid=""
    tracked_child_pids=()
}

update_record_intent() {
    local stage="$1"
    mutation_started=1
    if [[ -n "$recovery_dir" && -d "$recovery_dir" ]]; then
        printf '%s\n' "$stage" >>"$recovery_dir/intents.log" 2>/dev/null || true
        printf 'intent=%s\n' "$stage" >>"${recovery_dir}.state" 2>/dev/null || true
    fi
}

signal_read_pidfile() {
    local f="$1"
    if [[ ! -f "$f" ]]; then
        printf ''
        return 1
    fi
    local raw
    raw=$(trim_space "$(cat "$f" 2>/dev/null || true)")
    if [[ -z "$raw" ]]; then
        printf ''
        return 1
    fi
    if ! [[ "$raw" =~ ^[1-9][0-9]*$ ]]; then
        printf ''
        return 1
    fi
    printf '%s' "$raw"
    return 0
}

signal_log_proc_snapshot() {
    local pid="$1"
    [[ -d "$proc_root/$pid" ]] || return 0
    local cwd_line cmd_line
    cwd_line=$(readlink -f "$proc_root/$pid/cwd" 2>/dev/null || echo "<unread>")
    cmd_line=$(tr '\0' ' ' <"$proc_root/$pid/cmdline" 2>/dev/null || echo "<unread>")
    echo "[update] signal: pre-kill snapshot pid=$pid cwd=$cwd_line cmdline=${cmd_line:0:500}"
}

signal_wait_pid_exit() {
    local pid="$1"
    local reason_tag="$2"
    local waited=0
    while kill -0 "$pid" 2>/dev/null; do
        if [[ $waited -ge $active_timeout ]]; then
            echo "[update] signal: $reason_tag pid=$pid still alive after ${active_timeout}s — sending SIGKILL" >&2
            kill -KILL "$pid" 2>/dev/null || true
            sleep 1
            return 0
        fi
        sleep 1
        waited=$((waited + 1))
    done
}

signal_launch_wrapper() {
    local run_sh="$1"
    if [[ ! -f "$run_sh" ]]; then
        fail "GO_TRADER_RUN_SH ($run_sh) does not exist"
    fi
    if [[ ! -x "$run_sh" ]]; then
        fail "GO_TRADER_RUN_SH ($run_sh) is not executable"
    fi
    setsid nohup bash "$run_sh" >>"$signal_log_out" 2>&1 &
    signal_wrapper_pid=$!
    sleep 1
}

signal_launch_wrapper_nonfatal() {
    local run_sh="$1"
    if [[ ! -f "$run_sh" ]]; then
        echo "[update] recovery: GO_TRADER_RUN_SH ($run_sh) does not exist" >&2
        return 1
    fi
    if [[ ! -x "$run_sh" ]]; then
        echo "[update] recovery: GO_TRADER_RUN_SH ($run_sh) is not executable" >&2
        return 1
    fi
    setsid nohup bash "$run_sh" >>"$signal_log_out" 2>&1 &
    signal_wrapper_pid=$!
    sleep 1
    return 0
}

restart_uses_signal_pid() {
    [[ "$restart_mode" == "signal" || "$restart_uses_signal" == 1 ]]
}

require_signal_restart_prereqs() {
    case "$(update_signal_prereq_status "$PWD" "$proc_root" "$go_trader_pidfile" "$go_trader_run_sh")" in
        missing-proc)
            fail "systemd unit missing and signal fallback requires Linux (/proc); install the unit or use --restart-mode signal on Linux with pidfile+run.sh"
            ;;
        missing-pidfile)
            fail "systemd unit missing and signal fallback requires pidfile ($go_trader_pidfile); start via wrapper once (scripts/create-run-sh.sh) or install the systemd unit"
            ;;
        missing-wrapper)
            fail "systemd unit missing and signal fallback requires GO_TRADER_RUN_SH ($go_trader_run_sh); create via scripts/create-run-sh.sh or install the systemd unit"
            ;;
        wrapper-not-executable)
            fail "systemd unit missing and signal fallback requires executable GO_TRADER_RUN_SH ($go_trader_run_sh)"
            ;;
    esac
}

ensure_prev_main_pid_for_signal() {
    if [[ -n "$prev_main_pid" ]]; then
        return 0
    fi
    prev_main_pid=$(signal_read_pidfile "$go_trader_pidfile" || true)
    if [[ -n "$prev_main_pid" ]] && kill -0 "$prev_main_pid" 2>/dev/null; then
        signal_log_proc_snapshot "$prev_main_pid"
    fi
}

run_signal_restart() {
    ensure_prev_main_pid_for_signal
    if [[ -n "$prev_main_pid" ]] && kill -0 "$prev_main_pid" 2>/dev/null; then
        echo "[update] signal: SIGTERM old trader pid=$prev_main_pid" >&2
        kill -TERM "$prev_main_pid" 2>/dev/null || true
        signal_wait_pid_exit "$prev_main_pid" "post-swap-old-trader"
    else
        echo "[update] signal: old pid not running before respawn — launching wrapper" >&2
    fi
    signal_launch_wrapper "$go_trader_run_sh"
}

rollback_wait_signal_pidfile() {
    local rb_waited=0
    while [[ $rb_waited -lt $active_timeout ]]; do
        local cur_rb=""
        cur_rb=$(signal_read_pidfile "$go_trader_pidfile" || true)
        if [[ -n "$cur_rb" ]] && kill -0 "$cur_rb" 2>/dev/null; then
            echo "[update] rollback: signal respawn pid=$cur_rb (${rb_waited}s)"
            return 0
        fi
        sleep 1
        rb_waited=$((rb_waited + 1))
    done
    echo "[update] rollback: signal wrapper did not produce a live pid in $go_trader_pidfile within ${active_timeout}s" >&2
    return 1
}

signal_stop_pidfile_and_stray() {
    local pidfile="$1"
    local cur=""
    cur=$(signal_read_pidfile "$pidfile" || true)
    if [[ -n "$cur" ]] && kill -0 "$cur" 2>/dev/null; then
        echo "[update] signal: SIGTERM pid=$cur (from $pidfile)" >&2
        kill -TERM "$cur" 2>/dev/null || true
        signal_wait_pid_exit "$cur" "rollback-stop"
    else
        echo "[update] signal: no live pid in $pidfile (cur=${cur:-empty})" >&2
    fi
    signal_sweep_stray_instance_procs
}

signal_kill_pidfile_process_then_respawn() {
    local pidfile="$1"
    local run_sh="$2"
    signal_stop_pidfile_and_stray "$pidfile"
    signal_launch_wrapper_nonfatal "$run_sh"
}

run_rsync_from() {
    local src="$1"
    local dest="$2"
    if ! command -v rsync >/dev/null 2>&1; then
        fail "rsync not on PATH — install rsync or omit --rsync-from"
    fi
    update_managed_rsync_excludes "$dest" || fail "could not build managed-set exclusions for $dest"
    local -a rsync_owner=()
    if [[ "$EUID" == "0" ]]; then
        rsync_owner=(--no-owner --no-group)
    fi
    echo "[update] rsync: $src/ -> $dest/ (excludes deployment .git, secrets, state DB, venv, binaries, signal log)"
    run_tracked_child rsync -a ${rsync_owner[@]+"${rsync_owner[@]}"} --delete "${UPDATE_MANAGED_EXCLUDES[@]}" "$src/" "$dest/" \
        || fail "rsync from $src to $dest failed"
    update_pause_if_requested rsync_mid
    if update_should_fail_at rsync_mid; then
        printf 'partial-rsync\n' >"$dest/.update-partial-rsync"
        rm -f "$dest/README.md"
        fail "forced mid-rsync failure after partial transfer"
    fi
}

warn_execstart_vs_swap() {
    local unit="$1"
    local exec_line binary swap_abs bin_abs swap_res
    exec_line=$(systemctl show -p ExecStart --value "$unit" 2>/dev/null | head -n 1 || true)
    [[ -n "$exec_line" ]] || return 0
    binary=$(execstart_main_binary "$exec_line")
    [[ -n "$binary" ]] || return 0
    swap_abs="$(pwd)/go-trader"
    if [[ "$binary" != /* ]]; then
        echo "[update] warning: $unit ExecStart does not start with an absolute binary path ($binary); verify manually." >&2
        return 0
    fi
    bin_abs=$(update_canonicalize_path "$binary")
    swap_res=$(update_canonicalize_path "$swap_abs")
    if [[ "$bin_abs" != "$swap_res" ]]; then
        echo "[update] warning: $unit ExecStart binary resolves to ($bin_abs) but this script swapped ($swap_res); restart may not run the binary just installed. Check: systemctl cat $unit | grep ExecStart" >&2
    fi
}

systemd_unit_manages_this_instance() {
    [[ "$(update_signal_redirect_probe "$1" "$(pwd)")" == "redirect" ]]
}

signal_sweep_stray_instance_procs() {
    [[ -d "$proc_root" ]] || return 0
    local repo_abs
    repo_abs=$(update_canonicalize_path "$(pwd)")
    [[ -n "$repo_abs" ]] || return 0
    local entry pid comm pid_cwd
    for entry in "$proc_root"/[0-9]*; do
        [[ -e "$entry" ]] || continue
        pid="${entry#"$proc_root"/}"
        kill -0 "$pid" 2>/dev/null || continue
        comm=$(cat "$proc_root/$pid/comm" 2>/dev/null || true)
        pid_cwd=$(readlink -f "$proc_root/$pid/cwd" 2>/dev/null || true)
        [[ "$(update_should_sweep_proc "$comm" "$pid_cwd" "$repo_abs")" == "sweep" ]] || continue
        echo "[update] rollback: sweeping stray go-trader pid=$pid (cwd=$pid_cwd) sharing this instance's state DB" >&2
        kill -TERM "$pid" 2>/dev/null || true
        signal_wait_pid_exit "$pid" "rollback-sweep"
    done
    return 0
}

verify_cur_restart_pid() {
    if restart_uses_signal_pid; then
        signal_read_pidfile "$go_trader_pidfile" || true
    else
        local p
        p=$(systemctl show -p MainPID --value "$service_unit" 2>/dev/null || echo "")
        if [[ "$p" == "0" ]]; then
            printf ''
        else
            printf '%s' "$p"
        fi
    fi
}

run_recovery_probe() {
    if update_should_fail_at restore_probe; then
        echo "[update] recovery: forced restore_probe failure" >&2
        return 1
    fi
    local -a admission_args=(-E GO_TRADER_PROBE_REGIME_SIDE_ADMISSION=off) admission_env=(GO_TRADER_PROBE_REGIME_SIDE_ADMISSION=off) recovery_id_args=()
    local recovery_identity="" id_line
    recovery_identity=$(update_config_identity_path scheduler/config.json 2>/dev/null) || recovery_identity=""
    UPDATE_PROBE_DEPLOYMENT_CONFIG="$recovery_identity"
    while IFS= read -r id_line; do
        [[ -n "$id_line" ]] && recovery_id_args+=("$id_line")
    done < <(update_probe_identity_args ./go-trader "$recovery_identity")
    if [[ -n "$egress_deployment" ]]; then
        local ep_owner="$probe_owner" line
        [[ -n "$ep_owner" ]] || ep_owner=$(update_unit_owner "$service_unit" 2>/dev/null || true)
        [[ -n "$ep_owner" ]] || return 1
        local -a ep_args=()
        while IFS= read -r line; do
            [[ -n "$line" ]] && ep_args+=("$line")
        done < <(update_egress_probe_args "$service_unit" "$egress_deployment")
        update_probe_as_owner "$repo_root" "$ep_owner" "$repo_root/go-trader" scheduler/config.json "${ep_args[@]}" "${admission_args[@]}"
        return $?
    fi
    if [[ -n "$probe_owner" ]]; then
        update_probe_as_owner "$repo_root" "$probe_owner" "$repo_root/go-trader" scheduler/config.json "${admission_args[@]}"
        return $?
    fi
    env "${admission_env[@]}" ./go-trader probe ${recovery_id_args[@]+"${recovery_id_args[@]}"}
}

verify_recovery_health() {
    if update_should_fail_at restore_health; then
        echo "[update] recovery: forced restore_health failure" >&2
        return 1
    fi
    local -a ports=()
    if [[ -n "${STATUS_PORT:-}" ]]; then
        ports+=("$STATUS_PORT")
        if [[ -n "$pre_update_status_port" && "$pre_update_status_port" != "$STATUS_PORT" ]]; then
            ports+=("$pre_update_status_port")
        fi
    else
        ports+=("${pre_update_status_port:-8099}")
    fi
    local rec_health_timeout="${RECOVERY_HEALTH_TIMEOUT:-$health_timeout}"
    if [[ "$rec_health_timeout" -lt 30 ]]; then
        rec_health_timeout=30
    fi
    local waited=0 p body cur_main_pid
    while [[ $waited -lt $rec_health_timeout ]]; do
        for p in "${ports[@]}"; do
            body=$(curl -fsS --max-time 2 "http://localhost:${p}/health" 2>/dev/null || true)
            if [[ -n "$body" ]]; then
                if [[ -z "$prev_running_version" || "$body" == *"\"version\":\"$prev_running_version\""* ]]; then
                    cur_main_pid=$(verify_cur_restart_pid)
                    if [[ -n "$cur_main_pid" && ( -z "$prev_main_pid" || "$prev_main_pid" != "$cur_main_pid" ) ]]; then
                        echo "[update] recovery: /health version=${prev_running_version:-unknown} OK on port $p (pid ${prev_main_pid:-<none>} -> $cur_main_pid)" >&2
                        return 0
                    fi
                fi
            fi
        done
        sleep 1
        waited=$((waited + 1))
    done
    echo "[update] recovery: /health did not report version=${prev_running_version:-unknown} with a fresh PID within ${rec_health_timeout}s" >&2
    return 1
}

start_and_verify_recovered_service() {
    if restart_uses_signal_pid; then
        signal_launch_wrapper_nonfatal "$go_trader_run_sh" || return 1
        rollback_wait_signal_pidfile || return 1
        verify_recovery_health || return 1
        return 0
    fi
    local rb_rc=0
    sudo systemctl restart "$service_unit" || rb_rc=$?
    if [[ $rb_rc -eq 5 ]]; then
        echo "[update] recovery: systemd unit $service_unit not found — trying signal respawn" >&2
        case "$(update_signal_prereq_status "$PWD" "$proc_root" "$go_trader_pidfile" "$go_trader_run_sh")" in
            missing-proc|missing-pidfile)
                echo "[update] recovery: signal fallback unavailable (need Linux + pidfile)" >&2
                return 1
                ;;
            missing-wrapper|wrapper-not-executable)
                echo "[update] recovery: signal fallback unavailable (missing executable $go_trader_run_sh)" >&2
                return 1
                ;;
        esac
        restart_uses_signal=1
        signal_stop_pidfile_and_stray "$go_trader_pidfile"
        signal_launch_wrapper_nonfatal "$go_trader_run_sh" || return 1
        rollback_wait_signal_pidfile || return 1
        verify_recovery_health || return 1
        return 0
    fi
    if [[ $rb_rc -ne 0 ]]; then
        echo "[update] recovery: systemctl restart failed with exit $rb_rc" >&2
        return 1
    fi
    local rb_waited=0
    while [[ $rb_waited -lt $active_timeout ]]; do
        if systemctl is-active --quiet "$service_unit"; then
            echo "[update] recovery: previous binary active again (${prev_running_version:-unknown})"
            verify_recovery_health || return 1
            return 0
        fi
        sleep 1
        rb_waited=$((rb_waited + 1))
    done
    echo "[update] recovery: previous binary did not reach active within ${active_timeout}s" >&2
    return 1
}

on_update_signal() {
    local sig="$1"
    if [[ "$BASHPID" != "$main_shell_pid" ]]; then
        return 0
    fi
    IFS=$' \t\n'
    caught_signal="$sig"
    failure_reason="interrupted by SIG${sig} in phase=${phase_name:-unknown}"
    echo "[update] interrupted by SIG${sig} in phase=${phase_name:-unknown}" >&2
    stop_update_children
    case "$sig" in
        INT) exit 130 ;;
        HUP) exit 129 ;;
        *) exit 143 ;;
    esac
}

update_exit_coordinator() {
    local exit_rc=$?
    if [[ "$BASHPID" != "$main_shell_pid" ]]; then
        return "$exit_rc"
    fi
    if [[ "$coordinator_done" == "1" ]]; then
        return "$exit_rc"
    fi
    coordinator_done=1
    coordinator_active=1
    IFS=$' \t\n'
    set +e
    trap '' TERM INT HUP EXIT

    if [[ "$update_succeeded" == "1" && "$exit_rc" -eq 0 ]]; then
        if [[ -n "$tree_owner" ]]; then
            if ! update_restore_tree_owner "$owner_scope" "$tree_owner" "$tree_owner_snapshot"; then
                echo "[update] WARNING: files this update wrote under $owner_scope may still be owned by root; check with: find $owner_scope -xdev -user root" >&2
            fi
        fi
        rm -f "$tree_owner_snapshot" "$egress_state_file"
        if [[ -n "$recovery_dir" ]]; then
            rm -rf "$recovery_dir" "${recovery_dir}.state"
        fi
        if [[ "$update_lock_held" == "1" ]]; then
            update_release_lock "$recovery_root" "$recovery_key" "$main_shell_pid"
            update_lock_held=0
        fi
        exit 0
    fi

    stop_update_children

    [[ "$exit_rc" -eq 0 ]] && exit_rc=1
    if [[ -z "$failure_reason" && -n "$recovery_dir" && -f "$recovery_dir/subshell_failure_reason" ]]; then
        failure_reason=$(cat "$recovery_dir/subshell_failure_reason" 2>/dev/null || true)
    fi
    [[ -n "$failure_reason" ]] || failure_reason="command exited with status $exit_rc in phase=${phase_name:-unknown}"

    if [[ "$mutation_started" != "1" ]]; then
        if [[ "$update_lock_held" == "1" ]]; then
            rm -f ./go-trader.new "$egress_state_file"
            if [[ -n "$egress_staged" ]]; then
                rm -rf "$(dirname "$egress_staged")" 2>/dev/null || true
            fi
            if [[ -n "$tree_owner" && -n "$tree_owner_snapshot" && -f "$tree_owner_snapshot" ]]; then
                update_restore_tree_owner "$owner_scope" "$tree_owner" "$tree_owner_snapshot" >/dev/null 2>&1 || true
            fi
            if [[ "$snapshot_started" == "1" && -n "$recovery_dir" && -d "$recovery_dir" && ! -f "$recovery_root/${recovery_key}.incomplete" ]]; then
                rm -rf "$recovery_dir" "${recovery_dir}.state"
            fi
            update_release_lock "$recovery_root" "$recovery_key" "$main_shell_pid"
            update_lock_held=0
        fi
        rm -f "$tree_owner_snapshot"
        exit "$exit_rc"
    fi

    echo "[update] recovery: starting recovery after failure ($failure_reason)" >&2
    if [[ -n "${GO_TRADER_UPDATE_RECOVERY_SLEEP_SEC:-}" ]]; then
        sleep "${GO_TRADER_UPDATE_RECOVERY_SLEEP_SEC}"
    fi

    local stage_stop_service="skipped"
    local stage_restore_files="pending"
    local stage_restore_venv="pending"
    local stage_restore_binaries="pending"
    local stage_restore_external="skipped"
    local stage_restore_ownership="skipped"
    local venv_owner_status="skipped"
    local stage_recovery_probe="skipped"
    local stage_recovery_service="skipped"
    local stage_rh_identity="skipped"
    local stage_rh_binding="skipped"
    local stage_restore_config="skipped"

    if [[ "$restart_attempted" == "1" ]]; then
        if restart_uses_signal_pid; then
            signal_stop_pidfile_and_stray "$go_trader_pidfile"
            stage_stop_service="ok"
        else
            local pre_stop_state pre_stop_pid stop_waited=0 cur_stop_pid=""
            pre_stop_state=$(systemctl show -p ActiveState --value "$service_unit" 2>/dev/null || true)
            pre_stop_pid=$(systemctl show -p MainPID --value "$service_unit" 2>/dev/null || true)
            echo "[update] recovery: stopping $service_unit before file restore (ActiveState=${pre_stop_state:-unknown} MainPID=${pre_stop_pid:-0})" >&2
            sudo systemctl stop "$service_unit" >/dev/null 2>&1 || true
            while [[ $stop_waited -lt $active_timeout ]]; do
                cur_stop_pid=$(systemctl show -p MainPID --value "$service_unit" 2>/dev/null || echo "0")
                if [[ -z "$cur_stop_pid" || "$cur_stop_pid" == "0" ]]; then
                    break
                fi
                sleep 1
                stop_waited=$((stop_waited + 1))
            done
            cur_stop_pid=$(systemctl show -p MainPID --value "$service_unit" 2>/dev/null || echo "0")
            if [[ -z "$cur_stop_pid" || "$cur_stop_pid" == "0" ]]; then
                stage_stop_service="ok"
            else
                echo "[update] recovery: $service_unit MainPID=$cur_stop_pid still running after stop" >&2
                stage_stop_service="failed"
            fi
        fi
    fi

    if update_restore_snapshot_files "$repo_root" "$recovery_dir" "${rsync_from:+1}"; then
        stage_restore_files="ok"
    else
        stage_restore_files="failed"
        echo "[update] recovery: failed to restore managed files and git state from $recovery_dir" >&2
    fi

    if update_restore_snapshot_venv "$repo_root" "$recovery_dir"; then
        stage_restore_venv="ok"
    else
        stage_restore_venv="failed"
        echo "[update] recovery: failed to restore .venv from $recovery_dir" >&2
    fi

    if update_restore_snapshot_binaries "$repo_root" "$recovery_dir"; then
        stage_restore_binaries="ok"
        update_feed_weight_rollback_notice "$repo_root/go-trader" || true
    else
        stage_restore_binaries="failed"
        echo "[update] recovery: failed to restore binaries from $recovery_dir" >&2
    fi

    if [[ -n "$egress_staged" ]]; then
        rm -rf "$(dirname "$egress_staged")" 2>/dev/null || true
    fi
    if [[ "$unit_mutated" == "1" || "$unit_reloaded" == "1" || "$journal_mutated" == "1" || "$egress_controller_mutated" == "1" || "$cpu_dropin_mutated" == "1" ]]; then
        if update_restore_snapshot_external "$recovery_dir" "$unit_mutated" "$unit_reloaded" "$journal_mutated" "$egress_controller_mutated" "$egress_state_file" "$cpu_dropin_mutated"; then
            stage_restore_external="ok"
        else
            stage_restore_external="failed"
        fi
    fi

    if update_should_fail_at restore_ownership; then
        stage_restore_ownership="failed"
        venv_owner_status="failed"
        echo "[update] recovery: forced restore_ownership failure" >&2
    elif [[ -n "$tree_owner" ]]; then
        if update_restore_tree_owner "$owner_scope" "$tree_owner" "$tree_owner_snapshot"; then
            stage_restore_ownership="ok"
        else
            stage_restore_ownership="failed"
            echo "[update] recovery: failed to restore tree ownership under $owner_scope to $tree_owner" >&2
        fi
        if [[ "$owner_scope" == "$repo_root" ]]; then
            if venv_owner_status=$(update_owner_runs_venv_status "$repo_root"); then
                :
            else
                venv_owner_status="failed"
                stage_restore_ownership="failed"
                echo "[update] recovery: owner $(update_path_owner_name "$repo_root") cannot run restored .venv/bin/python3" >&2
            fi
        fi
    fi

    if [[ -n "$recovery_dir" && -f "$recovery_dir/feed_config.promoting" ]]; then
        if update_should_fail_at restore_config; then
            stage_restore_config="failed"
            echo "[update] recovery: forced restore_config failure" >&2
        elif update_feed_config_restore "$recovery_dir"; then
            stage_restore_config="ok"
            echo "[update] recovery: config=ok (the live feed config is the pre-update bytes again, before the recovery probe)" >&2
        else
            stage_restore_config="failed"
            echo "[update] recovery: failed to restore the live feed config from $recovery_dir/feed_config.live" >&2
        fi
    fi

    local had_go_trader_snap=0
    if [[ -f "$recovery_dir/manifest.env" ]]; then
        had_go_trader_snap=$(
            source "$recovery_dir/manifest.env" 2>/dev/null || true
            printf '%s' "${had_go_trader:-0}"
        )
    fi

    if [[ "$stage_stop_service" == "failed" || "$stage_restore_files" != "ok" || "$stage_restore_venv" != "ok" || "$stage_restore_binaries" != "ok" || "$stage_restore_external" == "failed" || "$stage_restore_ownership" == "failed" || "$stage_restore_config" == "failed" ]]; then
        stage_recovery_probe="blocked"
        stage_recovery_service="blocked"
        echo "[update] recovery: probe=blocked service=blocked (earlier recovery stage failed)" >&2
    else
        if [[ "$had_go_trader_snap" == "1" && -x "$repo_root/go-trader" ]]; then
            if run_recovery_probe; then
                stage_recovery_probe="ok"
                echo "[update] recovery: probe=ok" >&2
            else
                stage_recovery_probe="failed"
                echo "[update] recovery: probe=failed (restored binary probe failed; not starting trader)" >&2
            fi
            if [[ -n "$tree_owner" ]]; then
                if ! update_restore_tree_owner "$owner_scope" "$tree_owner" "$tree_owner_snapshot"; then
                    stage_restore_ownership="failed"
                fi
            fi
        else
            stage_recovery_probe="skipped"
            echo "[update] recovery: probe=skipped (no pre-update binary)" >&2
        fi

        if [[ "$restart_attempted" == "1" ]]; then
            if update_robinhood_identity_rollback_check "$repo_root/go-trader"; then
                stage_rh_identity="ok"
            else
                stage_rh_identity="blocked"
            fi
            if update_robinhood_binding_rollback_check "$repo_root/go-trader"; then
                stage_rh_binding="ok"
            else
                stage_rh_binding="blocked"
            fi
        fi

        if [[ "$stage_recovery_probe" == "failed" || "$stage_restore_ownership" == "failed" ]]; then
            stage_recovery_service="blocked"
            echo "[update] recovery: service=blocked (probe or post-probe ownership failed)" >&2
        elif [[ "$stage_rh_identity" == "blocked" ]]; then
            stage_recovery_service="blocked"
            echo "[update] recovery: service=blocked (Robinhood coin spelling in the config differs from the state files and the restored binary does not prove the #1908 coin identity rule)" >&2
        elif [[ "$stage_rh_binding" == "blocked" ]]; then
            stage_recovery_service="blocked"
            echo "[update] recovery: service=blocked (open live Robinhood books carry account binding columns and the restored binary does not prove the #1921 account binding, or the check could not read the state)" >&2
        elif [[ "$restart_attempted" == "1" ]]; then
            if start_and_verify_recovered_service; then
                stage_recovery_service="ok"
            else
                stage_recovery_service="failed"
            fi
        elif [[ "$restart" == "1" && "$prev_pid_was_alive" == "1" && -n "$prev_main_pid" ]]; then
            local check_cur_pid=""
            check_cur_pid=$(verify_cur_restart_pid)
            if update_pid_alive "$prev_main_pid" && [[ -z "$check_cur_pid" || "$check_cur_pid" == "$prev_main_pid" ]]; then
                stage_recovery_service="ok"
                echo "[update] recovery: service=ok (original trader pid=$prev_main_pid unchanged)" >&2
            else
                stage_recovery_service="failed"
                echo "[update] recovery: service=failed (original trader pid=$prev_main_pid changed or exited; cur=${check_cur_pid:-none})" >&2
            fi
        else
            stage_recovery_service="skipped"
        fi
    fi

    local stages_summary="stop_service=$stage_stop_service files=$stage_restore_files venv=$stage_restore_venv binaries=$stage_restore_binaries config=$stage_restore_config external=$stage_restore_external ownership=$stage_restore_ownership venv_owner=$venv_owner_status probe=$stage_recovery_probe rh_identity=$stage_rh_identity rh_binding=$stage_rh_binding service=$stage_recovery_service"
    local any_failed=0
    case " $stages_summary " in
        *"=failed "*|*"=blocked "*) any_failed=1 ;;
    esac

    rm -f "$tree_owner_snapshot" "$egress_state_file"
    if [[ "$any_failed" == "0" ]]; then
        echo "[update] recovery: complete ($stages_summary)" >&2
        if [[ -n "$recovery_dir" ]]; then
            rm -rf "$recovery_dir" "${recovery_dir}.state"
        fi
    else
        update_write_incomplete_marker "$recovery_root" "$recovery_key" "$repo_root" "$recovery_dir" "$failure_reason" "$stages_summary"
        local clear_cmd="bash scripts/update.sh --clear-recovery"
        [[ "$EUID" == "0" ]] && clear_cmd="sudo bash scripts/update.sh --clear-recovery"
        echo "[update] recovery: INCOMPLETE ($stages_summary)" >&2
        echo "[update] recovery: snapshot retained at $recovery_dir (manifest: $recovery_dir/manifest.env, marker: $recovery_root/${recovery_key}.incomplete)" >&2
        echo "[update] recovery: ACTION REQUIRED: inspect $recovery_dir, repair the deployment, then run: $clear_cmd" >&2
    fi

    if [[ "$update_lock_held" == "1" ]]; then
        update_release_lock "$recovery_root" "$recovery_key" "$main_shell_pid"
        update_lock_held=0
    fi
    exit "$exit_rc"
}


begin_phase preflight

repo_root=$(update_git "$PWD" rev-parse --show-toplevel) || fail "$PWD is not inside a git checkout that git can read (see the git error above)"
cd "$repo_root"

if [[ "$clear_recovery" == "1" ]]; then
    update_clear_recovery "$repo_root" "$main_shell_pid" || exit 1
    end_phase
    exit 0
fi

if [[ "$update_all" == "1" ]]; then
    forward_all_signal() {
        local sig="$1"
        local child_sig="$sig"
        [[ "$sig" == "INT" ]] && child_sig="TERM"
        if [[ -n "$all_child_pid" ]] && kill -0 "$all_child_pid" 2>/dev/null; then
            kill "-$child_sig" "$all_child_pid" 2>/dev/null || true
            wait "$all_child_pid" 2>/dev/null || true
        fi
        case "$sig" in
            INT) exit 130 ;;
            HUP) exit 129 ;;
            *) exit 143 ;;
        esac
    }
    trap 'forward_all_signal TERM' TERM
    trap 'forward_all_signal INT' INT
    trap 'forward_all_signal HUP' HUP

    scan_root="$(trim_space "${GO_TRADER_UPDATE_ALL_ROOT:-}")"
    scan_root_explicit=0
    if [[ -n "$scan_root" ]]; then
        scan_root_explicit=1
    else
        scan_root=$(dirname "$repo_root")
    fi
    declare -a child_args=()
    skip_next=0
    for ((i = 0; i < ${#orig_argv[@]}; i++)); do
        if [[ $skip_next -eq 1 ]]; then
            skip_next=0
            continue
        fi
        a="${orig_argv[$i]}"
        if [[ "$a" == "--all" ]]; then
            continue
        fi
        if [[ "$a" == --update-all-root=* ]]; then
            scan_root="$(trim_space "${a#*=}")"
            scan_root_explicit=1
            continue
        fi
        if [[ "$a" == "--update-all-root" ]]; then
            scan_root="$(trim_space "${orig_argv[$((i + 1))]}")"
            scan_root_explicit=1
            skip_next=1
            continue
        fi
        child_args+=("$a")
    done
    declare -a discovered=()
    declare -a discovery_sources=()
    if [[ "$scan_root_explicit" != "1" ]]; then
        before_count=${#discovered[@]}
        while IFS= read -r line; do
            [[ -n "$line" ]] && discovered+=("$line")
        done < <(discover_deployment_dirs_from_systemd)
        [[ ${#discovered[@]} -gt $before_count ]] && discovery_sources+=("systemd")
    fi
    if [[ -d "$scan_root" ]]; then
        shopt -s nullglob
        glob_dirs=( "$scan_root"/go-trader-*/ )
        shopt -u nullglob
        if [[ ${#glob_dirs[@]} -gt 0 ]]; then
            discovered+=( "${glob_dirs[@]}" )
            discovery_sources+=("glob")
        fi
    elif [[ "$scan_root_explicit" == "1" ]]; then
        fail "GO_TRADER_UPDATE_ALL_ROOT / --update-all-root is not a directory: $scan_root"
    fi
    if [[ ${#discovered[@]} -eq 0 ]]; then
        fail "no deployments found: no ACTIVE go-trader systemd units (systemctl absent or none active) and no directories match $scan_root/go-trader-*/ (batch root: $scan_root). Set --update-all-root <dir> / GO_TRADER_UPDATE_ALL_ROOT, or start the deployments' systemd units."
    fi
    declare -a canon=()
    for d in "${discovered[@]}"; do
        canon+=("$(canonicalize_deployment_dir "$d")")
    done
    declare -a all_dirs=()
    while IFS= read -r line; do
        [[ -n "$line" ]] && all_dirs+=("$line")
    done < <(printf '%s\n' "${canon[@]}" | sort -u | order_deployments_feeds_first)
    discovery_source=$(IFS='+'; printf '%s' "${discovery_sources[*]}")
    echo "[update] --all: ${#all_dirs[@]} deployment dir(s) via ${discovery_source} discovery"
    declare -A unit_for_dir=()
    declare -a unit_map_warnings=()
    while IFS= read -r row; do
        [[ -n "$row" ]] || continue
        row_canon="${row%%|*}"
        row_unit="${row#*|}"
        [[ -n "$row_canon" && -n "$row_unit" ]] || continue
        if [[ -n "${unit_for_dir[$row_canon]:-}" && "${unit_for_dir[$row_canon]}" != "$row_unit" ]]; then
            unit_map_warnings+=("$row_canon ${unit_for_dir[$row_canon]} $row_unit")
            continue
        fi
        unit_for_dir["$row_canon"]="$row_unit"
    done < <(discover_deployment_unit_map)
    if [[ ${#unit_map_warnings[@]} -gt 0 ]]; then
        for warn_row in "${unit_map_warnings[@]}"; do
            read -r warn_dir warn_first warn_extra <<<"$warn_row"
            echo "[update] --all: WARNING: multiple active systemd units own $warn_dir ($warn_first, $warn_extra); using $warn_first" >&2
        done
    fi
    fail_count=0
    skip_count=0
    skip_no_deploy=0
    skip_no_route=0
    update_count=0
    for d in "${all_dirs[@]}"; do
        if [[ ! -d "$d" ]]; then
            echo "[update] --all: skipping $d (no longer a directory)" >&2
            skip_count=$((skip_count + 1))
            skip_no_deploy=$((skip_no_deploy + 1))
            continue
        fi
        if [[ ! -f "${d}scheduler/config.json" ]]; then
            echo "[update] --all: skipping $(cd "$d" && pwd) (no scheduler/config.json — not a deployment)" >&2
            skip_count=$((skip_count + 1))
            skip_no_deploy=$((skip_no_deploy + 1))
            continue
        fi
        mapped_unit="${unit_for_dir[$d]:-}"
        if [[ -z "$mapped_unit" ]]; then
            mapped_unit=$(update_convention_unit_for_dir "$d")
        fi
        echo "[update] --all: $(cd "$d" && pwd) role=$(update_deployment_role "$d")"
        # resolve_child_unit_override is the tested helper that decides the
        # child's effective unit + argv. Production runs must share that
        # single decision so tests cover the real branch.
        declare -a _rco_lines=()
        while IFS= read -r _line || [[ -n "$_line" ]]; do
            _rco_lines+=("$_line")
        done < <(resolve_child_unit_override "$service_unit" "$mapped_unit" "${child_args[@]}")
        resolved_unit="${_rco_lines[0]:-$service_unit}"
        declare -a resolved_child_args=()
        for ((_i = 1; _i < ${#_rco_lines[@]}; _i++)); do
            [[ -n "${_rco_lines[$_i]}" ]] && resolved_child_args+=("${_rco_lines[$_i]}")
        done
        if [[ -n "$mapped_unit" ]]; then
            echo "[update] --all: $(cd "$d" && pwd) -> unit $resolved_unit (auto-resolved from systemd)"
        else
            echo "[update] --all: $(cd "$d" && pwd) -> unit $resolved_unit (no active systemd unit; falling back)"
        fi
        declare -a _own_lines=()
        owner_root=$(update_git "$d" rev-parse --show-toplevel 2>/dev/null || true)
        if [[ -n "$owner_root" ]]; then
            while IFS= read -r _line || [[ -n "$_line" ]]; do
                _own_lines+=("$_line")
            done < <(update_restart_owner_decision "$owner_root" "$resolved_unit" "$restart_mode" "$go_trader_pidfile" "$go_trader_run_sh" "$proc_root")
        else
            _own_lines=(unknown "$restart_mode" - "git cannot resolve the deployment root of $d")
        fi
        owner_text="route=${_own_lines[1]:-$restart_mode}, LoadState=${_own_lines[2]:--}: ${_own_lines[3]:-no detail}"
        if [[ "${_own_lines[0]:-unknown}" == "no-owner" ]]; then
            if ! update_check_incomplete_marker "$(update_recovery_root)" "$(update_recovery_key "$owner_root")" "$owner_root"; then
                echo "[update] --all: FAILED in $(cd "$d" && pwd) (incomplete recovery marker blocks update of $owner_root; inspect the saved snapshot and run --clear-recovery; its restart route also cannot succeed: $owner_text)" >&2
                fail_count=$((fail_count + 1))
                continue
            fi
            echo "[update] --all: WARNING: skipping $(cd "$d" && pwd) (restart route cannot succeed: $owner_text; nothing was changed)" >&2
            skip_count=$((skip_count + 1))
            skip_no_route=$((skip_no_route + 1))
            continue
        fi
        echo "[update] --all: $(cd "$d" && pwd) restart route: ${_own_lines[0]:-unknown} ($owner_text)"
        update_count=$((update_count + 1))
        child_rc=0
        if [[ "$(type -t bash 2>/dev/null || true)" == "function" ]]; then
            (cd "$d" && GO_TRADER_SERVICE="$resolved_unit" bash "$THIS_SCRIPT" "${resolved_child_args[@]}") || child_rc=$?
        else
            (cd "$d" && GO_TRADER_SERVICE="$resolved_unit" exec bash "$THIS_SCRIPT" "${resolved_child_args[@]}") &
            all_child_pid=$!
            wait "$all_child_pid" || child_rc=$?
            all_child_pid=""
        fi
        if [[ "$child_rc" -ne 0 ]]; then
            echo "[update] --all: FAILED in $d" >&2
            fail_count=$((fail_count + 1))
        fi
    done
    if [[ $fail_count -ne 0 ]]; then
        fail "--all completed with $fail_count failing instance(s) ($update_count updated, $skip_count skipped)"
    fi
    if [[ $update_count -eq 0 ]]; then
        fail "--all updated 0 deployments ($skip_count of ${#all_dirs[@]} discovered dir(s) skipped: $skip_no_deploy gone or without scheduler/config.json, $skip_no_route with no restart route that can succeed). Check discovery: --update-all-root <dir> / GO_TRADER_UPDATE_ALL_ROOT, or systemd unit WorkingDirectory; for restart-route skips, read the WARNING lines above."
    fi
    if [[ $skip_no_route -gt 0 ]]; then
        echo "[update] --all: WARNING: $skip_no_route deployment(s) skipped because their restart route cannot succeed; nothing in them was changed (see the WARNING lines above)" >&2
    fi
    echo "[update] --all: all instances OK ($update_count updated, $skip_count skipped of ${#all_dirs[@]} discovered)"
    exit 0
fi

trap 'on_update_signal TERM' TERM
trap 'on_update_signal INT' INT
trap 'on_update_signal HUP' HUP
trap update_exit_coordinator EXIT

refuse_unconfined_tree() {
    local tree="$1" role="$2" issues owners
    owners="top $(update_path_owner_name "$tree"), .git $(update_path_owner_name "${tree%/}/.git")"
    if ! issues=$(update_foreign_tree_check "$tree"); then
        printf '%s\n' "$issues" >&2
        if [[ -n "${SUDO_UID:-}" ]] && grep -qx "$SUDO_UID" <<<"$(update_tree_foreign_accounts "$tree")"; then
            echo "[update] you ran this through sudo, and your account owns $tree: run the update as your account without sudo (it calls sudo itself only for systemd steps)" >&2
        fi
        fail "$role $tree ($owners) belongs in part to an account other than root, and root would build and run code from it, but the listed units or owners let that account change files in it outside scheduler/ and logs/ (or run without ProtectSystem=strict). Run those units from the go-trader@.service template, whose sandbox keeps the rest of the tree read-only, or give the tree to root"
    fi
}

give_back_tree_owner() {
    [[ -n "$tree_owner" ]] || return 0
    if update_should_fail_at give_back_owner; then
        rm -f ./go-trader.new
        fail "forced give_back_owner failure $1; the binary and the running service are unchanged"
    fi
    update_restore_tree_owner "$owner_scope" "$tree_owner" "$tree_owner_snapshot" && return 0
    rm -f ./go-trader.new
    fail "could not give the root-written files under $owner_scope back to $(update_path_owner_name "$owner_scope") $1; the binary and the running service are unchanged"
}

if [[ -n "$(update_tree_foreign_accounts "$repo_root")" ]]; then
    refuse_unconfined_tree "$repo_root" "the deployment"
    tree_owner=$(update_tree_foreign_owner "$repo_root")
    owner_scope="$repo_root"
    if [[ -z "$tree_owner" && -d "$repo_root/.git" && ! -L "$repo_root/.git" ]]; then
        tree_owner=$(update_tree_foreign_owner "$repo_root/.git")
        owner_scope="$repo_root/.git"
    fi
    probe_owner=$(update_tree_foreign_owner "$repo_root")
    [[ -n "$probe_owner" ]] || probe_owner=$(update_tree_foreign_owner "$repo_root/.git")
fi

uv_bin=$(update_resolve_tool uv) \
    || fail "uv not on PATH and not at $(update_tool_fixed_text uv) — install uv system-wide so every account finds it (SKILL.md → Prerequisites)"
if [[ "$EUID" == "0" ]]; then
    uv_env=(UV_LINK_MODE=copy)
fi

go_bin=$(update_resolve_tool go) \
    || fail "go not on PATH and not found at $(update_tool_fixed_text go)"

update_preflight_rsync \
    || fail "rsync preflight failed — install a working rsync on PATH (SKILL.md → Prerequisites)"

if [[ ! -f scheduler/config.json ]]; then
    cat >&2 <<EOF
[update] scheduler/config.json not found in $(pwd).

update.sh must run from a deployment directory (where scheduler/config.json
exists). scheduler/config.json is gitignored, so a bare source clone has none
and the probe phase would later fail without it.

If this IS your deployment directory, copy scheduler/config.example.json to
scheduler/config.json and fill in API keys (see SKILL.md → Configure).

If you moved config out of the tree (#1056), scheduler/config.json should be a
symlink to e.g. /var/lib/go-trader/<instance>/config.json — recreate it with
scripts/migrate-config-out-of-tree.sh or \`ln -s <target> scheduler/config.json\`.

If you are syncing source to multiple deployment instances, build in the
source repo and run scripts/update.sh from each deployment instance.
EOF
    fail "scheduler/config.json missing — refusing to mutate tree from a non-deployment directory"
fi

update_managed_rsync_excludes "$repo_root" \
    || fail "could not establish managed-set exclusions for $repo_root; refusing to mutate deployment"

if [[ "$restart" == "1" ]]; then
    declare -a restart_owner=()
    while IFS= read -r _line || [[ -n "$_line" ]]; do
        restart_owner+=("$_line")
    done < <(update_restart_owner_decision "$repo_root" "$service_unit" "$restart_mode" "$go_trader_pidfile" "$go_trader_run_sh" "$proc_root")
    restart_owner_text="route=${restart_owner[1]:-$restart_mode}, LoadState=${restart_owner[2]:--}: ${restart_owner[3]:-no detail}"
    if [[ "${restart_owner[0]:-unknown}" == "no-owner" ]]; then
        update_check_incomplete_marker "$(update_recovery_root)" "$(update_recovery_key "$repo_root")" "$repo_root" \
            || fail "incomplete recovery marker blocks update of $repo_root; inspect the saved snapshot and run --clear-recovery"
        fail "restart route cannot succeed for $repo_root ($restart_owner_text); nothing was changed. Install or repair the systemd unit, start the deployment once through its wrapper so it writes the pidfile, or update without --restart"
    fi
    echo "[update] restart route: ${restart_owner[0]:-unknown} ($restart_owner_text)"
fi

recovery_root=$(update_recovery_root)
recovery_key=$(update_recovery_key "$repo_root")
lock_rc=0
update_acquire_lock "$recovery_root" "$recovery_key" "$main_shell_pid" "$repo_root" || lock_rc=$?
if [[ "$lock_rc" -eq 2 ]]; then
    fail "cannot create or access recovery directory $recovery_root"
elif [[ "$lock_rc" -eq 3 ]]; then
    fail "incomplete recovery marker blocks update of $repo_root; inspect the saved snapshot and run --clear-recovery"
elif [[ "$lock_rc" -ne 0 ]]; then
    fail "another update is already in progress for $repo_root"
fi
update_lock_held=1
recovery_dir="$recovery_root/$recovery_key"

update_check_incomplete_marker "$recovery_root" "$recovery_key" "$repo_root" \
    || fail "incomplete recovery marker blocks update of $repo_root; inspect the saved snapshot and run --clear-recovery"
update_pause_if_requested locked

if [[ -n "$tree_owner" ]]; then
    echo "[update] $owner_scope belongs to $(update_path_owner_name "$owner_scope"); git trusts only this tree for each command, and files this update writes there are given back to that owner"
    tree_owner_snapshot=$(mktemp "${TMPDIR:-/tmp}/go-trader-owner.XXXXXX") || fail "could not create a temporary file for the ownership list"
    if ! update_owner_snapshot "$owner_scope" "$tree_owner_snapshot"; then
        rm -f "$tree_owner_snapshot"
        tree_owner_snapshot=""
        fail "could not list the root-owned paths under $owner_scope before the update; nothing changed"
    fi
fi

if [[ -n "$rsync_from" ]]; then
    rsync_from=$(cd "$rsync_from" && pwd)
    if [[ "$(pwd)" == "$rsync_from" ]]; then
        fail "--rsync-from cannot be the deployment directory ($(pwd))"
    fi
    rsync_src_top=$(update_git_top "$rsync_from" 2>/dev/null || printf '%s' "$rsync_from")
    rsync_src_owner=$(update_tree_foreign_accounts "$rsync_src_top")
    if [[ -n "$rsync_src_owner" ]]; then
        refuse_unconfined_tree "$rsync_src_top" "the --rsync-from source"
    fi
    if update_git_top "$rsync_from" >/dev/null; then
        ver=$(update_git_version "$rsync_from") \
            || fail "could not read the version of the --rsync-from source $rsync_from, a git checkout (see the git error above); refusing to stamp the build as dev"
        if [[ "$ver" != *-mod ]]; then
            build_export_tree="$rsync_from"
            build_export_commit=$(update_git "$rsync_from" rev-parse HEAD) \
                || fail "could not read HEAD of the --rsync-from source $rsync_from (see the git error above)"
        elif [[ -n "$rsync_src_owner" ]]; then
            fail "the --rsync-from source $rsync_from belongs to $(update_path_owner_name "$rsync_from") and has tracked changes against its HEAD ($ver); root builds only committed code from a tree another account owns. Commit or revert the changes, or when the files already match a release, move HEAD to it without touching files (git reset <release>)"
        fi
    else
        ver=dev
        if [[ -n "$rsync_src_owner" ]]; then
            fail "the --rsync-from source $rsync_from belongs to $(update_path_owner_name "$rsync_from") and is not a git checkout; root builds only committed code from a tree another account owns"
        fi
        echo "[update] --rsync-from source $rsync_from is not a git checkout; the build is stamped dev"
    fi
fi

pre_pull_sha=$(update_git "$repo_root" rev-parse HEAD 2>/dev/null || echo "")

if [[ "$restart" == "1" && "$restart_mode" == "signal" ]]; then
    if systemd_unit_manages_this_instance "$service_unit"; then
        echo "[update] signal: systemd unit '$service_unit' is active and its ExecStart runs this binary ($(pwd)/go-trader) — routing restart through systemctl to avoid spawning an out-of-cgroup duplicate (#850). Set GO_TRADER_SERVICE to target a different unit, or stop the unit to use signal mode." >&2
        restart_mode="systemd"
    else
        case "$(update_signal_prereq_status "$PWD" "$proc_root" "$go_trader_pidfile" "$go_trader_run_sh")" in
            missing-proc)
                fail "RESTART_MODE=signal requires Linux (/proc); use systemd mode on other OSes"
                ;;
            missing-pidfile)
                fail "signal mode: pidfile missing ($go_trader_pidfile). Start the instance once via your wrapper so it writes the pidfile."
                ;;
        esac
    fi
fi

if [[ "$restart" == "1" && "$restart_mode" == "systemd" ]]; then
    cpu_dropin_path=$(update_cpu_dropin_path "$service_unit")
    unit_sync_source_path=$(update_unit_source_path "$repo_root" "$service_unit")
    unit_sync_installed_path=$(trim_space "$(systemctl show -p FragmentPath --value "$service_unit" 2>/dev/null || true)")
    if [[ -n "$unit_sync_source_path" && -n "$unit_sync_installed_path" ]]; then
        if [[ "$(update_unit_fragment_scope "$unit_sync_installed_path")" != "etc" ]]; then
            fail "systemd unit $service_unit loads from $unit_sync_installed_path, outside /etc/systemd/system — update.sh will not overwrite a vendor or generator unit. Install the shipped unit with 'sudo bash scripts/install-service.sh', or set GO_TRADER_SERVICE / --unit to the unit this deployment owns."
        fi
    fi
fi

if [[ "$restart_mode" == "systemd" ]]; then
    egress_deployment=$(update_egress_deployment "$service_unit")
fi
if [[ -n "$egress_deployment" ]]; then
    if ! update_egress_valid_deployment "$egress_deployment"; then
        fail "unit $service_unit sets an invalid GO_TRADER_EGRESS_DEPLOYMENT; repair its egress drop-in (SKILL.md Egress proxy mode)"
    fi
    if [[ "$EUID" != "0" ]]; then
        fail "egress proxy deployment $egress_deployment updates as root, because the update rebuilds its root-owned egress controller: sudo bash scripts/update.sh --restart"
    fi
    if [[ ! -f "$UPDATE_EGRESS_MANIFEST_DIR/$egress_deployment.json" ]]; then
        fail "egress manifest $UPDATE_EGRESS_MANIFEST_DIR/$egress_deployment.json is missing; reinstall with scripts/egress-install.sh"
    fi
    echo "[update] egress: deployment $egress_deployment (controller go-trader-egress@$egress_deployment.service)"
fi

if [[ -z "$rsync_from" ]]; then
    build_paths=(
        scheduler
        shared_scripts
        shared_strategies
        shared_tools
        platforms
        backtest
        pyproject.toml
        uv.lock
    )

    if [[ -n "$(update_git "$repo_root" --no-optional-locks status --porcelain --untracked-files=no -- "${build_paths[@]}")" ]]; then
        update_git "$repo_root" --no-optional-locks status --short -- "${build_paths[@]}" >&2
        fail "working tree has uncommitted changes in build-input paths; commit, stash, or revert first"
    fi
    if [[ -n "$(update_git "$repo_root" --no-optional-locks status --porcelain --untracked-files=no)" ]]; then
        echo "[update] warning: uncommitted changes outside build-input paths (will survive git pull):" >&2
        update_git "$repo_root" --no-optional-locks status --short >&2
    fi

    untracked=$(update_git "$repo_root" --no-optional-locks ls-files --others --exclude-standard \
        scheduler shared_scripts shared_strategies shared_tools platforms backtest 2>/dev/null || true)
    untracked_root=$(update_git "$repo_root" --no-optional-locks ls-files --others --exclude-standard 2>/dev/null | grep -v '/' || true)
    if [[ -n "$untracked" || -n "$untracked_root" ]]; then
        echo "[update] warning: untracked files (the Go build uses only committed sources; they stay in the tree):" >&2
        [[ -n "$untracked" ]] && echo "$untracked" >&2
        [[ -n "$untracked_root" ]] && echo "$untracked_root" >&2
    fi
fi

prev_running_version=""
if [[ -x ./go-trader ]]; then
    prev_running_version=$(./go-trader version 2>/dev/null || echo "")
fi
echo "[update] previous binary version: ${prev_running_version:-<none>}"

prev_main_pid=""
prev_pid_was_alive=0
if [[ "$restart" == "1" && "$restart_mode" == "signal" ]]; then
    prev_main_pid=$(signal_read_pidfile "$go_trader_pidfile") || fail "signal mode: could not read valid pid from $go_trader_pidfile"
    if ! kill -0 "$prev_main_pid" 2>/dev/null; then
        echo "[update] signal: warning: pid $prev_main_pid from pidfile is not running — capture is for bookkeeping only" >&2
    else
        prev_pid_was_alive=1
    fi
    signal_log_proc_snapshot "$prev_main_pid"
    repo_abs=$(update_canonicalize_path "$(pwd)")
    proc_cwd=$(readlink -f "$proc_root/$prev_main_pid/cwd" 2>/dev/null || true)
    if [[ -n "$proc_cwd" && -n "$repo_abs" && "$proc_cwd" != "$repo_abs" ]]; then
        echo "[update] signal: warning: process cwd ($proc_cwd) != repo root ($repo_abs)" >&2
    fi
else
    prev_main_pid=$(systemctl show -p MainPID --value "$service_unit" 2>/dev/null || echo "")
    if [[ "$prev_main_pid" == "0" ]]; then
        prev_main_pid=""
    fi
    if [[ -z "$prev_main_pid" && "$restart" == "1" ]]; then
        prev_main_pid=$(signal_read_pidfile "$go_trader_pidfile" || true)
    fi
    if [[ -n "$prev_main_pid" ]] && update_pid_alive "$prev_main_pid"; then
        prev_pid_was_alive=1
    fi
fi

pre_update_status_port="${UPDATE_CONFIG_STATUS_PORT:-8099}"

feed_stage_out=$(update_feed_staged_candidate "$repo_root" "$restart") \
    || fail "the staged feed config was refused (see above); nothing changed"
if [[ -n "$feed_stage_out" ]]; then
    feed_cfg_live="${feed_stage_out%%$'\n'*}"
    feed_cfg_staged="${feed_stage_out#*$'\n'}"
    echo "[update] config: $feed_cfg_staged is a staged feed config; the new binary is probed against a root-held copy of it, and that copy replaces $feed_cfg_live only after the binary swap"
fi

end_phase

begin_phase snapshot
snapshot_started=1
update_take_snapshot "$repo_root" "$recovery_dir" "$unit_sync_source_path" "$unit_sync_installed_path" "$egress_deployment" "$cpu_dropin_path" \
    || fail "pre-update snapshot failed in $recovery_dir; nothing in $repo_root was modified"
if [[ -n "$feed_cfg_staged" ]]; then
    update_feed_config_snapshot "$recovery_dir" "$feed_cfg_live" "$feed_cfg_staged" \
        || fail "could not copy $feed_cfg_live and $feed_cfg_staged into $recovery_dir; nothing changed"
    feed_cfg_candidate="$recovery_dir/feed_config.candidate"
    echo "[update] config: saved the live feed config and the candidate (sha256 $(update_file_fingerprint "$feed_cfg_candidate")) in $recovery_dir"
fi
snapshot_ready=1
echo "[update] snapshot: saved pre-update state in $recovery_dir"
update_pause_if_requested snapshot_done
end_phase

if [[ -n "$rsync_from" ]]; then
    begin_phase rsync
    update_record_intent rsync
    tree_mutated=1
    run_rsync_from "$rsync_from" "$(pwd)"
    end_phase
else
    begin_phase pull
    update_record_intent pull
    tree_mutated=1
    update_pause_if_requested pull
    if update_should_fail_at pull; then
        printf '\n# partial-pull-mutation\n' >>"$repo_root/README.md"
        fail "forced git pull failure in $repo_root"
    fi
    run_tracked_child update_git "$repo_root" pull --ff-only || fail "git pull --ff-only failed in $repo_root (see the git error above)"
    post_pull_sha=$(update_git "$repo_root" rev-parse HEAD 2>/dev/null || echo "")
    end_phase
fi

begin_phase sync
update_record_intent sync
run_tracked_child env ${uv_env[@]+"${uv_env[@]}"} "$uv_bin" sync "${uv_sync_flags[@]}" \
    || fail "uv sync failed in $repo_root"
update_pause_if_requested sync
if update_should_fail_at sync; then
    fail "forced uv sync failure after dependency mutation"
fi
give_back_tree_owner "after uv sync"
if [[ "$owner_scope" == "$repo_root" && -n "$tree_owner" ]] && ! update_owner_runs_venv "$repo_root"; then
    fail "after uv sync, $(update_path_owner_name "$repo_root") cannot run $repo_root/.venv/bin/python3 ($(readlink -f .venv/bin/python3 2>/dev/null || echo unresolved)); the service runs as that account. Install a Python every account can read, then rebuild the venv"
fi
end_phase

begin_phase build
update_record_intent build
if [[ -z "$rsync_from" ]]; then
    ver=$(update_git_version "$repo_root") \
        || fail "could not read the version of $repo_root (see the git error above); refusing to stamp the build as dev"
    build_export_tree="$repo_root"
    build_export_commit=$(update_git "$repo_root" rev-parse HEAD) \
        || fail "could not read HEAD of $repo_root (see the git error above)"
fi
rm -f ./go-trader.new
if update_should_fail_at build; then
    fail "forced go build failure"
fi
if [[ -n "$build_export_tree" ]]; then
    echo "[update] build: Go sources of $build_export_commit exported from $build_export_tree (untracked files are never built)"
    run_tracked_child update_build_go_export "$build_export_tree" "$build_export_commit" "$go_bin" "$ver" "$repo_root/go-trader.new" \
        || fail "go build of the exported sources failed"
else
    echo "[update] build: Go sources of the root-owned --rsync-from source $rsync_from/scheduler (never the deployment's scheduler/, which its service can write)"
    run_tracked_child env GOWORK=off GOFLAGS=-mod=readonly "$go_bin" -C "$rsync_from/scheduler" build -buildvcs=false -ldflags "-X main.Version=$ver" -o "$repo_root/go-trader.new" . \
        || fail "go build of $rsync_from/scheduler failed"
fi
if [[ ! -s ./go-trader.new ]]; then
    fail "go build produced empty go-trader.new"
fi
if [[ ! -x ./go-trader.new ]]; then
    fail "go-trader.new is not executable"
fi
echo "[update] built ${ver}: $(stat -c '%s' ./go-trader.new 2>/dev/null || stat -f '%z' ./go-trader.new) bytes"
if [[ -n "$egress_deployment" ]]; then
    egress_staged=$(update_egress_stage_controller "$egress_deployment" "$build_export_tree" "$build_export_commit" "$go_bin" "$ver" "$rsync_from") || {
        rm -f ./go-trader.new
        fail "egress controller build failed; the binary, the controller and the running service are unchanged"
    }
    echo "[update] egress: staged controller $egress_staged from the same sources (protocol $(update_egress_protocol "$egress_staged"))"
fi
end_phase

begin_phase probe
update_record_intent probe
give_back_tree_owner "before the probe"
probe_config_arg="scheduler/config.json"
probe_config_name="scheduler/config.json"
probe_root_config=()
probe_identity=$(update_config_identity_path scheduler/config.json 2>/dev/null) || probe_identity=""
probe_grant_config="scheduler/config.json"
if [[ -n "$feed_cfg_candidate" ]]; then
    probe_config_arg="stdin:$feed_cfg_candidate"
    probe_config_name="the staged feed config"
    probe_root_config=(--config "$feed_cfg_candidate")
    probe_identity="$feed_cfg_live"
    probe_grant_config="$feed_cfg_candidate"
    echo "[update] probe: checks go-trader.new against the root-held copy of $feed_cfg_staged; $feed_cfg_live is unchanged until the promotion"
fi
UPDATE_PROBE_DEPLOYMENT_CONFIG="$probe_identity"
while IFS= read -r line; do
    [[ -n "$line" ]] && probe_root_config+=("$line")
done < <(update_probe_identity_args ./go-trader.new "$probe_identity")
if [[ -n "$probe_identity" ]] && update_feed_weight_binary_capability ./go-trader.new; then
    echo "[update] probe: names the shared weight owner by $probe_identity (--deployment-config), so a private config copy is the same owner as the running service"
fi
probe_cert_args=()
probe_cert_env=()
probe_cert_resolved=$(update_unit_directional_cert_path "$service_unit") || fail "could not resolve GO_TRADER_DIRECTIONAL_CERT_PATH from $service_unit for the probe"
if [[ "$probe_cert_resolved" == SET\ * ]]; then
    probe_cert_args=(-E "GO_TRADER_DIRECTIONAL_CERT_PATH=${probe_cert_resolved#SET }")
    probe_cert_env=("GO_TRADER_DIRECTIONAL_CERT_PATH=${probe_cert_resolved#SET }")
    echo "[update] probe: GO_TRADER_DIRECTIONAL_CERT_PATH=${probe_cert_resolved#SET } from $service_unit, so regime_side admission reads the artifact the service reads"
fi
if [[ -n "$egress_deployment" ]]; then
    egress_probe_owner="$probe_owner"
    [[ -n "$egress_probe_owner" ]] || egress_probe_owner=$(update_unit_owner "$service_unit") || fail "could not resolve the user of $service_unit for the probe"
    echo "[update] probe: egress deployment $egress_deployment; runs as uid:gid $egress_probe_owner with the unit's environment files, so it checks the proxy policy and the controller"
    egress_probe_args=()
    while IFS= read -r line; do
        [[ -n "$line" ]] && egress_probe_args+=("$line")
    done < <(update_egress_probe_args "$service_unit" "$egress_deployment")
    probe_ok=0
    update_probe_as_owner "$repo_root" "$egress_probe_owner" "$repo_root/go-trader.new" "$probe_config_arg" "${egress_probe_args[@]}" ${probe_cert_args[@]+"${probe_cert_args[@]}"} && probe_ok=1
elif [[ -n "$probe_owner" ]]; then
    echo "[update] probe: runs as $(id -nu "${probe_owner%%:*}" 2>/dev/null || printf 'uid %s' "${probe_owner%%:*}") under the unit sandbox, on a private copy of $probe_config_name, because that account can change the config and the scripts it names"
    probe_ok=0
    update_probe_as_owner "$repo_root" "$probe_owner" "$repo_root/go-trader.new" "$probe_config_arg" ${probe_cert_args[@]+"${probe_cert_args[@]}"} && probe_ok=1
else
    probe_ok=0
    env -u GO_TRADER_PROBE_REGIME_SIDE_ADMISSION ${probe_cert_env[@]+"${probe_cert_env[@]}"} ./go-trader.new probe ${probe_root_config[@]+"${probe_root_config[@]}"} && probe_ok=1
fi
update_pause_if_requested probe
if update_should_fail_at probe; then
    probe_ok=0
fi
if [[ "$probe_ok" != 1 ]]; then
    rm -f ./go-trader.new
    if [[ -n "$feed_cfg_candidate" ]]; then
        fail "go-trader.new probe rejected the staged feed config $feed_cfg_staged — refusing to swap; the binary and $feed_cfg_live are unchanged"
    fi
    if [[ "$(update_deployment_role "$repo_root")" == "feed" ]]; then
        hint_live=$(update_feed_config_live_path "$repo_root" || printf 'scheduler/config.json')
        echo "[update] probe: hint: when the new binary needs a changed feed config (for example a request_budget weight policy), stage the candidate at $hint_live.staged and rerun update.sh --restart; the update probes, promotes and recovers both together" >&2
    fi
    fail "go-trader.new probe rejected the freshly synced Python — refusing to swap"
fi
grant_unit=""
[[ "$restart" == "1" && "$restart_mode" == "systemd" ]] && grant_unit="$service_unit"
if ! update_feed_weight_grant_check "$grant_unit" "$probe_grant_config" ./go-trader.new; then
    rm -f ./go-trader.new
    fail "the shared feed weight record needs a writable /var/lib/go-trader/shared that the service account owns for this participating config — refusing to swap; the binary and the running service are unchanged"
fi
update_feed_weight_rollout_notice ./go-trader ./go-trader.new "$probe_grant_config"
verify_health_timeout=$((health_timeout + SECONDS - phase_start + 1))
end_phase

if [[ -n "$tree_owner" ]]; then
    begin_phase ownership
    update_record_intent ownership
    if update_should_fail_at ownership || ! update_restore_tree_owner "$owner_scope" "$tree_owner" "$tree_owner_snapshot"; then
        rm -f ./go-trader.new
        fail "could not give the root-written files under $owner_scope back to $(update_path_owner_name "$owner_scope"); the binary and the running service are unchanged"
    fi
    end_phase
fi

if [[ "$restart" == "1" && "$restart_mode" == "systemd" && -n "$unit_sync_source_path" && -n "$unit_sync_installed_path" ]]; then
    begin_phase journal
    update_record_intent journal
    journal_mutated=1
    if update_should_fail_at journal || ! update_sync_journal_namespace "$repo_root" "$unit_sync_source_path" "${UPDATE_JOURNALD_ETC_DIR:-/etc/systemd}" "$recovery_dir/journal_mutation.env"; then
        rm -f ./go-trader.new
        fail "journald namespace config for $unit_sync_source_path could not be installed; the go-trader binary, the unit and the running service were left unchanged"
    fi
    end_phase
fi

begin_phase swap
update_record_intent swap_prev
swap_stage="before_prev"
rm -f ./go-trader.prev
if [[ -e ./go-trader ]]; then
    if update_should_fail_at swap_before_prev; then
        fail "forced failure before moving go-trader to go-trader.prev"
    fi
    mv -f ./go-trader ./go-trader.prev
fi
swap_stage="between_renames"
if update_should_fail_at swap_between_renames; then
    fail "forced failure between swap renames (go-trader moved to go-trader.prev, go-trader.new not yet moved)"
fi
update_record_intent swap_new
mv -f ./go-trader.new ./go-trader
swap_stage="swapped"
if update_should_fail_at swap_after_new; then
    fail "forced failure immediately after binary swap"
fi
end_phase

if [[ -n "$feed_cfg_candidate" ]]; then
    begin_phase config
    update_record_intent config_promote
    : >"$recovery_dir/feed_config.promoting"
    if update_should_fail_at config_promote_before; then
        fail "forced failure before promoting the staged feed config"
    fi
    feed_cfg_live_now=$(update_feed_config_live_path "$repo_root") || feed_cfg_live_now=""
    [[ "$feed_cfg_live_now" == "$feed_cfg_live" ]] \
        || fail "the live feed config now resolves to ${feed_cfg_live_now:-nothing}, not the $feed_cfg_live recorded in the snapshot; refusing to promote"
    feed_live_sha=$(sed -n 's/^feed_config_live_sha=//p' "$recovery_dir/feed_config.env")
    feed_cand_sha=$(sed -n 's/^feed_config_candidate_sha=//p' "$recovery_dir/feed_config.env")
    update_feed_config_install "$recovery_dir/feed_config.live" "$feed_cfg_live.prev" "$feed_cfg_live" "$feed_live_sha" \
        || fail "could not keep the previous feed config as $feed_cfg_live.prev"
    update_feed_config_install "$feed_cfg_candidate" "$feed_cfg_live" "$feed_cfg_live" "$feed_cand_sha" \
        || fail "could not promote the staged feed config to $feed_cfg_live"
    echo "[update] config: promoted the probed candidate to $feed_cfg_live (sha256 $feed_cand_sha); the previous bytes are in $feed_cfg_live.prev"
    if update_should_fail_at config_promote_after; then
        fail "forced failure after promoting the staged feed config"
    fi
    end_phase
fi

begin_phase agent-info
agent_info_cfg=()
[[ -f scheduler/config.json ]] && agent_info_cfg=(--config scheduler/config.json)
if ./go-trader agent-info "${agent_info_cfg[@]}" --bootstrap-md --append-changelog; then
    echo "[update] refreshed AGENTS.generated.md"
else
    echo "[update] warning: agent-info --bootstrap-md failed (non-fatal); AGENTS.generated.md not refreshed" >&2
fi
end_phase

if [[ "$restart" != "1" ]]; then
    if [[ -n "$egress_staged" ]]; then
        rm -rf "$(dirname "$egress_staged")"
        echo "[update] egress: the staged controller was discarded; it is installed only with --restart"
    fi
    update_succeeded=1
    echo "[update] build OK at $ver (skipping restart; pass --restart to enable)"
    exit 0
fi

status_port="${STATUS_PORT:-}"
if [[ -z "$status_port" && -f scheduler/config.json ]]; then
    status_port="${pre_update_status_port:-8099}"
fi
status_port="${status_port:-8099}"

if [[ "$restart_mode" == "systemd" ]]; then
    begin_phase unit
    if [[ -z "$unit_sync_source_path" ]]; then
        echo "[update] unit: no shipped unit file matches '$service_unit' — leaving the installed unit alone (install it by hand with scripts/install-service.sh)"
    elif [[ -z "$unit_sync_installed_path" ]]; then
        echo "[update] unit: systemd reports no fragment path for '$service_unit' — skipping the unit install"
    else
        unit_needs_reload=$(trim_space "$(systemctl show -p NeedDaemonReload --value "$service_unit" 2>/dev/null || true)")
        unit_decision=$(update_unit_sync_decision "$unit_sync_installed_path" "$unit_sync_source_path" "$unit_needs_reload")
        case "$unit_decision" in
            install)
                update_record_intent unit_install
                unit_mutated=1
                if update_should_fail_at unit_install; then
                    fail "forced unit install failure for $unit_sync_installed_path"
                fi
                unit_sync_backup_path=$(update_unit_install_with_backup "$unit_sync_installed_path" "$unit_sync_source_path" "$recovery_dir/unit_mutation.env") \
                    || fail "could not install $unit_sync_source_path over $unit_sync_installed_path"
                echo "[update] unit: installed $unit_sync_installed_path from $unit_sync_source_path"
                if [[ -n "$unit_sync_backup_path" ]]; then
                    echo "[update] unit: previous unit retained as $unit_sync_backup_path"
                fi
                update_record_intent unit_daemon_reload_install
                unit_reloaded=1
                if update_should_fail_at daemon_reload_install || ! sudo systemctl daemon-reload; then
                    fail "systemctl daemon-reload failed after installing $unit_sync_installed_path"
                fi
                ;;
            skip)
                echo "[update] unit: $unit_sync_installed_path is a symlink whose target differs from $unit_sync_source_path — leaving the operator's link alone; re-point it or run 'sudo bash scripts/install-service.sh'" >&2
                ;;
            reload)
                echo "[update] unit: $unit_sync_installed_path already matches $unit_sync_source_path but systemd needs a reload"
                update_record_intent unit_daemon_reload_only
                unit_reloaded=1
                if update_should_fail_at daemon_reload_only || ! sudo systemctl daemon-reload; then
                    fail "systemctl daemon-reload failed for $service_unit"
                fi
                ;;
            *)
                echo "[update] unit: $unit_sync_installed_path already matches $unit_sync_source_path"
                ;;
        esac
    fi
    end_phase

    begin_phase cpu
    if [[ -z "$cpu_dropin_path" ]]; then
        echo "[update] cpu: $service_unit is not a go-trader@<instance> template unit; no CPU weight drop-in is managed for it"
    else
        cpu_load_state=$(trim_space "$(systemctl show -p LoadState --value "$service_unit" 2>/dev/null || true)")
        if [[ "$cpu_load_state" != "loaded" ]]; then
            echo "[update] cpu: $service_unit has LoadState=${cpu_load_state:-<unknown>}; leaving its CPU weight drop-in unchanged"
        else
            cpu_plan=$(update_cpu_dropin_plan "$service_unit" "$repo_root/go-trader" "$cpu_dropin_path")
            cpu_decision="${cpu_plan%% *}"
            cpu_weight="${cpu_plan#* }"
            case "$cpu_decision" in
                install|replace|remove)
                    update_record_intent cpu_dropin
                    cpu_dropin_mutated=1
                    if update_should_fail_at cpu_dropin; then
                        fail "forced CPU weight drop-in failure for $cpu_dropin_path"
                    fi
                    update_cpu_dropin_apply "$cpu_decision" "$cpu_dropin_path" "$cpu_weight" \
                        || fail "could not $cpu_decision the CPU weight drop-in $cpu_dropin_path"
                    if [[ "$cpu_decision" == "remove" ]]; then
                        echo "[update] cpu: removed $cpu_dropin_path"
                    else
                        echo "[update] cpu: wrote $cpu_dropin_path (CPUWeight=$cpu_weight, $cpu_decision)"
                    fi
                    if update_should_fail_at cpu_dropin_after_write; then
                        fail "forced failure after writing the CPU weight drop-in $cpu_dropin_path"
                    fi
                    if ! sudo systemctl daemon-reload; then
                        fail "systemctl daemon-reload failed after changing $cpu_dropin_path"
                    fi
                    ;;
                skip-symlink)
                    echo "[update] cpu: $cpu_dropin_path is a symlink; leaving the operator's link alone" >&2
                    ;;
                *)
                    if [[ -n "$cpu_weight" ]]; then
                        echo "[update] cpu: $cpu_dropin_path already sets CPUWeight=$cpu_weight"
                    else
                        echo "[update] cpu: no CPU weight drop-in for $service_unit"
                    fi
                    ;;
            esac
        fi
    fi
    end_phase

    warn_execstart_vs_swap "$service_unit"
    warn_missing_systemd_environment_files "$service_unit"

    if [[ -n "$egress_staged" ]]; then
        begin_phase egress
        update_record_intent egress_switch
        egress_state_file="$recovery_dir/egress_state.env"
        egress_rc=0
        if update_should_fail_at egress_switch; then
            egress_controller_mutated=1
            egress_rc=1
        else
            update_egress_switch_controller "$egress_deployment" "$egress_staged" "$egress_state_file" || egress_rc=$?
            if [[ -f "$egress_state_file" ]]; then
                egress_controller_mutated=1
            fi
        fi
        case "$egress_rc" in
            0) egress_switched=1 ;;
            2) ;;
            *)
                fail "egress controller switch failed for $egress_deployment"
                ;;
        esac
        end_phase
    fi

    begin_phase restart
    update_record_intent restart
    restart_attempted=1
    restart_rc=0
    if update_should_fail_at restart_cmd; then
        restart_rc=1
    else
        set +e
        sudo systemctl restart "$service_unit"
        restart_rc=$?
        set -e
    fi
    if [[ $restart_rc -eq 0 ]]; then
        if update_should_fail_at is_active_timeout; then
            fail "service did not reach active state within ${active_timeout}s (forced is_active_timeout)"
        fi
        waited=0
        until systemctl is-active --quiet "$service_unit"; do
            if [[ $waited -ge $active_timeout ]]; then
                fail "service did not reach active state within ${active_timeout}s"
            fi
            sleep 1
            waited=$((waited + 1))
        done
        echo "[update] systemd reports active: $service_unit (${waited}s)"
    elif [[ $restart_rc -eq 5 ]]; then
        echo "[update] systemd: unit $service_unit not found (exit $restart_rc) — falling back to signal restart" >&2
        require_signal_restart_prereqs
        restart_uses_signal=1
        run_signal_restart
    else
        fail "systemctl restart $service_unit failed with exit $restart_rc"
    fi
    end_phase
else
    echo "[update] cpu: RESTART_MODE=signal manages no systemd unit, so no CPU weight drop-in is written"
    begin_phase restart
    update_record_intent restart
    restart_attempted=1
    run_signal_restart
    end_phase
fi

begin_phase verify
if update_should_fail_at verify_health; then
    fail "/health verify failed (forced verify_health)"
fi
url="http://localhost:${status_port}/health"
waited=0
verified=0
echo "[update] /health: waits up to ${verify_health_timeout}s for $ver (HEALTH_TIMEOUT ${health_timeout}s plus the probe phase)"
while [[ $waited -lt $verify_health_timeout ]]; do
    body=$(curl -fsS --max-time 2 "$url" 2>/dev/null || true)
    if [[ -n "$body" ]]; then
        if [[ "$body" == *"\"version\":\"$ver\""* ]]; then
            cur_main_pid=$(verify_cur_restart_pid)
            if [[ -z "$cur_main_pid" ]]; then
                :
            elif [[ -n "$prev_main_pid" && "$prev_main_pid" == "$cur_main_pid" ]]; then
                :
            else
                echo "[update] /health version=$ver OK (pid ${prev_main_pid:-<none>} -> ${cur_main_pid:-<unknown>})"
                verified=1
                break
            fi
        fi
    fi
    sleep 1
    waited=$((waited + 1))
done
if [[ $verified -ne 1 ]]; then
    fail "/health verify failed — expected version=$ver and PID != ${prev_main_pid:-<none>} (last body: ${body:-<empty>})"
fi
end_phase

if [[ -n "$feed_cfg_candidate" ]]; then
    if [[ "$(update_file_fingerprint "$feed_cfg_staged")" == "$(update_file_fingerprint "$feed_cfg_candidate")" ]]; then
        rm -f -- "$feed_cfg_staged"
        echo "[update] config: removed $feed_cfg_staged after the health check passed"
    else
        echo "[update] config: WARNING: $feed_cfg_staged changed after it was copied; it is kept, and the promoted config is the probed copy" >&2
    fi
fi

update_succeeded=1
echo "[update] done: $ver running, previous=${prev_running_version:-<none>} retained as go-trader.prev"
