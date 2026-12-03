import { ref } from "vue";
import { adminAPI } from "@/api";
import {
  buildOpsMonitoringSettingsUpdate,
  pickOpsMonitoringSettings,
  type OpsMonitoringSettingsValues,
} from "../opsMonitoringSettings";

// The ops dashboard links to ?tab=features when monitoring is off.
export function getSettingsTabFromLocation<T extends string>(tabs: readonly { key: T }[]): T | null {
  const requested = new URLSearchParams(window.location.search).get("tab");
  return tabs.find((tab) => tab.key === requested)?.key ?? null;
}

export function useOpsMonitoringSettings() {
  // Config hard switch from ops/monitoring-status; null while unknown (old server or failure).
  const opsMonitoringConfigEnabled = ref<boolean | null>(null);
  // ops_* settings as last loaded / saved, to send each one only when the admin changes it.
  const loadedOpsMonitoringSettings = ref<OpsMonitoringSettingsValues | null>(null);

  function captureOpsMonitoringSettings(form: OpsMonitoringSettingsValues) {
    loadedOpsMonitoringSettings.value = pickOpsMonitoringSettings(form);
  }

  function getOpsMonitoringUpdate(form: OpsMonitoringSettingsValues) {
    return buildOpsMonitoringSettingsUpdate(
      form,
      loadedOpsMonitoringSettings.value,
      opsMonitoringConfigEnabled.value,
    );
  }

  // Optional: older servers lack ops/monitoring-status, so failures only mean "unknown".
  async function loadOpsMonitoringStatus() {
    try {
      const status = await adminAPI.ops.getMonitoringStatus();
      opsMonitoringConfigEnabled.value = status.config_enabled;
    } catch {
      opsMonitoringConfigEnabled.value = null;
    }
  }

  return {
    opsMonitoringConfigEnabled,
    captureOpsMonitoringSettings,
    getOpsMonitoringUpdate,
    loadOpsMonitoringStatus,
  };
}
