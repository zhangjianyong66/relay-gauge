"""核验收割器在清理后生成的真实 MySQL 故障凭证。"""

from enum import IntEnum
import json
import signal
import sys


class FaultCode(IntEnum):
    UNEXPECTED = 20
    IDENTITY_UNVERIFIED = 21
    INITIALIZE_NOT_REACHED = 22
    PROCESS_EXITED_EARLY = 23
    STOP_TIMEOUT = 24
    RECOVERY_TIMEOUT = 25
    STARTUP_TIMEOUT = 26
    RUNNER_EXIT = 27
    RECOVERY_UNVERIFIED = 28
    STORAGE_MISMATCH = 29
    CLEANUP_FAILED = 30

    @classmethod
    def from_exit(cls, status):
        try:
            return cls(status)
        except ValueError:
            return cls.RUNNER_EXIT


REQUIRED_SELF_TESTS = frozenset({
    "test_fault_diagnostics_are_classified_and_redacted",
    "test_node_each_file_needs_a_real_test",
    "test_quick_mysql_needs_fixture_evidence_including_subtests",
    "test_database_options_are_absent_without_selected_mysql",
    "test_quick_rejects_unexpected_skips_and_impossible_passes",
    "test_conditional_skip_cannot_be_promoted_or_hide_missing_cli",
    "test_effective_options_and_cli_are_bound_to_actual_execution",
    "test_traffic_rebuilds_raw_windows_and_contributions",
    "test_invalid_arguments_do_not_echo_values",
    "test_preflight_requires_tap_and_all_baseline_calibrations",
    "test_mysql_repeat_preflight_limits_scope_and_arguments",
    "test_mysql_repeat_keeps_separate_process_and_cleanup_evidence",
    "test_mysql_repeat_rejects_missing_test_before_database",
    "test_mysql_repeat_statistics_stops_on_missing_or_unsafe_evidence",
    "test_mysql_repeat_early_stop_excludes_unattempted_rounds",
    "test_mysql_repeat_statistics_never_overwrites_failure",
    "test_mysql_repeat_reports_only_verified_failure_sites",
    "test_mysql_repeat_failure_with_skip_counts_failure_and_stops",
    "test_mysql_repeat_detached_descendant_stops_statistics",
    "test_mysql_repeat_timeout_keeps_observed_terminal_and_timings",
    "test_mysql_repeat_batch_deadline_during_guard_handoff",
    "test_mysql_repeat_deadlines_stop_and_reap",
    "test_mysql_repeat_interrupt_keeps_completed_samples",
    "test_mysql_repeat_startup_counts_against_batch_budget",
    "test_mysql_repeat_build_timeout_reaps_compiler_before_startup",
    "test_mysql_repeat_stops_on_lost_identity_without_raw_output",
    "test_mysql_repeat_late_cleanup_failure_invalidates_last_pass",
    "test_mysql_repeat_redacts_traffic_checks",
    "test_five_linked_worktrees_admit_one_heavy_run",
    "test_actual_heavy_selection_and_repository_boundary",
    "test_wait_timeout_then_new_attempt_runs_again",
    "test_wait_reports_progress_and_holder_changes",
    "test_wait_reports_unknown_holder_without_entering",
    "test_wait_deadline_includes_lock_registration",
    "test_detached_nested_cleanup_precedes_unlock",
    "test_completed_self_test_with_live_descendant_stops_before_node",
    "test_unverified_process_cleanup_leaves_warning_without_database",
    "test_interrupted_wait_and_unknown_revision_do_not_affect_holder",
    "test_wait_detects_same_tree_commit_and_rechecks_plan_and_tools",
    "test_kill_releases_lock_but_never_claims_child_cleanup",
    "test_unsafe_lock_fails_closed_and_stale_description_does_not_block",
    "test_lost_description_cannot_unlock_live_holder",
    "test_parallel_verification_is_separate_from_normal_runs",
    "test_interrupted_holder_retains_lock_until_cleanup_then_reruns",
    "test_formal_requires_normal_heavy_coordination",
    "test_git_checks_stop_formal_execution_between_suites",
    "test_formal_replays_selection_and_requires_completed_stages",
    "test_formal_requires_actual_go_and_node_results",
    "test_verify_requires_mysql_identity_inventory_faults_and_cleanup",
    "test_browser_requires_both_executed_scenarios_and_versions",
    "test_preflight_only_is_not_a_test_or_reusable_pass",
    "test_probe_timeout_reaps_detached_child_and_reports_other_failures",
    "test_mysql_preflight_is_static_and_honors_disk_policy",
    "test_browser_launch_fails_before_business_tests_or_mysql",
    "test_interrupt_during_browser_preflight_cleans_profile_and_process",
    "test_repeated_interrupt_waits_before_removing_directory",
    "test_error_flood_does_not_create_disk_log",
    "test_diagnostics_only_emit_error_codes",
    "test_interrupts_deferred_through_pid_handoff",
    "test_shutdown_timeout_kills_and_reaps_before_cleanup",
    "test_unconfirmed_exit_preserves_directory",
    "test_stalled_guard_is_reaped_without_disk_retry",
    "test_stopped_guard_before_pid_handoff_processes_disconnect",
    "test_unexpected_clean_exit_fails",
    "test_guard_interruption_reaps_server",
    "test_tmpfs_directory_full_retries_on_disk",
    "test_tmpfs_failed_cleanup_prevents_disk_start",
    "test_guard_recovery_deadline_starts_at_injection",
    "test_faults_cannot_silently_change_storage",
    "test_checker_rejects_silently_skipped_directory_cleanup",
    "test_interrupted_final_cleanup_cannot_issue_success",
    "test_interrupted_checker_removes_private_directory",
    "test_killed_runner_does_not_leave_running_server",
    "test_completed_initialization_is_not_a_successful_injection",
    "test_ci_requires_verified_faults_not_just_phase_names",
    "test_empty_successful_checker_is_not_coverage",
    "test_failed_checker_cannot_claim_clean_database",
    "test_interrupted_orchestrator_waits_for_checker_cleanup",
    "test_real_mysql_faults_run_on_full_suites_only",
    "test_fault_injection_checks_control_instance_after_each_phase",
    "test_successful_empty_framework_suite_is_rejected",
    "test_framework_rejects_unexpected_skips",
})


def verify_self_tests(passed):
    if not isinstance(passed, list) or not all(isinstance(name, str) for name in passed):
        raise RuntimeError("缺少编排器自测结果")
    missing = REQUIRED_SELF_TESTS.difference(passed)
    if missing:
        raise RuntimeError("必要的 MySQL 自测未通过: " + ", ".join(sorted(missing)))


def verify_receipt(receipt, phase, storage):
    guard = phase == "guard"
    if not isinstance(receipt, dict):
        raise RuntimeError("缺少 MySQL 故障凭证")
    killed = -signal.SIGKILL
    expected = dict(runner_exit=0 if guard else killed, guard_exit=killed if guard else 0,
                    server_exit=killed if guard else None)
    for key, value in expected.items():
        if key not in receipt or type(receipt[key]) is not type(value) or receipt[key] != value:
            raise RuntimeError(f"MySQL 故障凭证退出状态不符: {phase}/{key}")
    elapsed = receipt.get("recovery_ms")
    if (receipt.get("phase") != phase or storage not in ("tmpfs", "磁盘") or receipt.get("storage") != storage
            or receipt.get("state") != "T" or receipt.get("cleanup") != "pass"
            or type(elapsed) is not int or not 0 <= elapsed <= 5000):
        raise RuntimeError(f"MySQL 故障凭证不符: {phase}")


def verify_report(report):
    if report.get("mode") != "full":
        raise RuntimeError("需要完整 full 报告；本机正式报告请用 ./scripts/test.sh verify-report 按选测阶段核验")
    verify_faults(report)


def verify_faults(report):
    verify_self_tests(report.get("orchestrator_passed"))
    required = ["initialize", "running", "guard"]
    evidence = report.get("mysql_fault_evidence")
    for name in ("orchestrator_tests", "mysql_fault_tests"):
        statuses = [stage.get("status") for stage in report.get("stages", []) if stage.get("name") == name]
        if statuses != ["pass"]:
            raise RuntimeError(f"缺少唯一成功阶段: {name}")
    if (report.get("status") != "pass" or report.get("cleanup") != "pass"
            or report.get("mysql_fault_cleanup") != "pass"
            or report.get("mysql_faults") != required or not isinstance(evidence, list) or len(evidence) != len(required)):
        raise RuntimeError("缺少完整的真实 MySQL 故障回归或清理结果")
    for phase, receipt in zip(required, evidence):
        verify_receipt(receipt, phase, report.get("mysql_storage"))


if __name__ == "__main__":
    try:
        with open(sys.argv[1]) as stream:
            verify_report(json.load(stream))
    except RuntimeError as error:
        sys.exit(str(error))
