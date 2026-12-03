import {
  normalizeProbeCoalescingInteger,
  normalizeProbeCoalescingMode,
  PROBE_COALESCING_DEFAULTS,
  PROBE_COALESCING_LIMITS,
  type ProbeCoalescingMode,
  type SystemSettings,
} from "@/api/admin/settings";

export interface ProbeCoalescingSettings {
  probe_coalescing_mode: ProbeCoalescingMode;
  probe_coalescing_window_seconds: number;
  probe_coalescing_leader_timeout_seconds: number;
  probe_coalescing_attempt_budget: number;
}

export const probeCoalescingDefaults: ProbeCoalescingSettings = {
  probe_coalescing_mode: PROBE_COALESCING_DEFAULTS.mode,
  probe_coalescing_window_seconds: PROBE_COALESCING_DEFAULTS.window_seconds,
  probe_coalescing_leader_timeout_seconds:
    PROBE_COALESCING_DEFAULTS.leader_timeout_seconds,
  probe_coalescing_attempt_budget: PROBE_COALESCING_DEFAULTS.attempt_budget,
};

export function normalizeProbeCoalescingSettings(
  source: Partial<ProbeCoalescingSettings>,
): ProbeCoalescingSettings {
  return {
    probe_coalescing_mode: normalizeProbeCoalescingMode(source.probe_coalescing_mode),
    probe_coalescing_window_seconds: normalizeProbeCoalescingInteger(
      source.probe_coalescing_window_seconds,
      PROBE_COALESCING_DEFAULTS.window_seconds,
      PROBE_COALESCING_LIMITS.window_seconds.min,
      PROBE_COALESCING_LIMITS.window_seconds.max,
    ),
    probe_coalescing_leader_timeout_seconds: normalizeProbeCoalescingInteger(
      source.probe_coalescing_leader_timeout_seconds,
      PROBE_COALESCING_DEFAULTS.leader_timeout_seconds,
      PROBE_COALESCING_LIMITS.leader_timeout_seconds.min,
      PROBE_COALESCING_LIMITS.leader_timeout_seconds.max,
    ),
    probe_coalescing_attempt_budget: normalizeProbeCoalescingInteger(
      source.probe_coalescing_attempt_budget,
      PROBE_COALESCING_DEFAULTS.attempt_budget,
      PROBE_COALESCING_LIMITS.attempt_budget.min,
      PROBE_COALESCING_LIMITS.attempt_budget.max,
    ),
  };
}

type OwnerSettings = ProbeCoalescingSettings & Pick<SystemSettings, "failure_billing_upstream_usage_only">;

export function buildOwnerSettingsUpdate(form: OwnerSettings): OwnerSettings {
  return {
    probe_coalescing_mode: form.probe_coalescing_mode,
    probe_coalescing_window_seconds: form.probe_coalescing_window_seconds,
    probe_coalescing_leader_timeout_seconds:
      form.probe_coalescing_leader_timeout_seconds,
    probe_coalescing_attempt_budget: form.probe_coalescing_attempt_budget,
    failure_billing_upstream_usage_only:
      form.failure_billing_upstream_usage_only,
  };
}
