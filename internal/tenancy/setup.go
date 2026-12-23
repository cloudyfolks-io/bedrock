package tenancy

import (
	ctrl "sigs.k8s.io/controller-runtime"
)

func SetupWithManager(mgr ctrl.Manager) error {
	tenants := &TenantReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}
	if err := tenants.SetupWithManager(mgr); err != nil {
		return err
	}
	projects := &ProjectReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}
	if err := projects.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&RoleReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&RuntimeRulesReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&StorageRulesReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		return err
	}
	return (&PodNetworkAdmissionReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)
}
