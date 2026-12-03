import { computed, ref } from "vue";
import { useWorkspacePerms } from "@/composables/useWorkspacePerms";
import type { AdminGroup } from "@/types";

export function useGroupActions(authStore: { readonly isSimpleMode: boolean }) {
  // The workspace permissions control visibility. The backend enforces access.
  const { canCreateGroups, canDeleteGroups, canBillGroups } = useWorkspacePerms();
  const showRateMultipliersAction = computed(
    () => canBillGroups.value && !authStore.isSimpleMode,
  );

  const showAccountPoliciesModal = ref(false);
  const accountPoliciesGroup = ref<AdminGroup | null>(null);

  function handleAccountPolicies(group: AdminGroup) {
    accountPoliciesGroup.value = group;
    showAccountPoliciesModal.value = true;
  }

  return {
    canCreateGroups,
    canDeleteGroups,
    canBillGroups,
    showRateMultipliersAction,
    showAccountPoliciesModal,
    accountPoliciesGroup,
    handleAccountPolicies,
  };
}
