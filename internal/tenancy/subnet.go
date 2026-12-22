package tenancy

import (
	"context"
	"errors"
	"net/netip"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

func usedCIDRs(tenant string, subnets []networkv1.Subnet, projects []iamv1.Project) []netip.Prefix {
	used := []netip.Prefix{}
	for _, subnet := range subnets {
		if subnet.Spec.NetworkRef != iamv1.DefaultNetworkName(tenant) {
			continue
		}
		if prefix, err := netip.ParsePrefix(subnet.Spec.CIDR); err == nil {
			used = append(used, prefix)
		}
	}
	for _, project := range projects {
		if project.Spec.TenantRef != tenant {
			continue
		}
		if prefix, err := netip.ParsePrefix(project.Status.Subnet); err == nil {
			used = append(used, prefix)
		}
	}
	return used
}

func subnetStep(subnet *networkv1.Subnet, applyErr error) Step {
	switch {
	case applyErr != nil:
		return failedStep(applyErr)
	case subnet == nil:
		return Step{Reason: ReasonWaitingForSubnet, Message: "subnet not found yet"}
	case commonv1.IsConditionTrue(subnet.Status.Conditions, commonv1.ConditionReady):
		return Step{Ready: true, Reason: ReasonReady}
	}
	if ready := meta.FindStatusCondition(subnet.Status.Conditions, commonv1.ConditionReady); ready != nil && ready.Message != "" {
		return Step{Reason: ReasonWaitingForSubnet, Message: ready.Message}
	}
	return Step{Reason: ReasonWaitingForSubnet, Message: "subnet has no status yet"}
}

func (r *ProjectReconciler) ensureSubnet(ctx context.Context, project iamv1.Project, tenant iamv1.Tenant) (string, Step) {
	cidr := project.Status.Subnet
	if cidr == "" {
		claimed, step, ok := r.claimSubnet(ctx, project, tenant)
		if !ok {
			return "", step
		}
		cidr = claimed
	}
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return cidr, failedStep(err)
	}
	desired := DesiredSubnet(project, prefix)
	applyErr := ssa.Apply(ctx, r.Client, WithOwner(&desired, &project, projectGVK), iamv1.TenancyFieldManager)
	return cidr, subnetStep(r.observeSubnet(ctx, desired), applyErr)
}

func (r *ProjectReconciler) claimSubnet(ctx context.Context, project iamv1.Project, tenant iamv1.Tenant) (string, Step, bool) {
	var claimed string
	var blocked Step
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		claimed, blocked, err = r.claimOnce(ctx, client.ObjectKeyFromObject(&project), tenant)
		return err
	})
	if err != nil {
		return "", failedStep(err), false
	}
	return claimed, blocked, claimed != ""
}

func (r *ProjectReconciler) claimOnce(ctx context.Context, key client.ObjectKey, tenant iamv1.Tenant) (string, Step, error) {
	var fresh iamv1.Project
	if err := r.Reader.Get(ctx, key, &fresh); err != nil {
		return "", Step{}, err
	}
	if fresh.Status.Subnet != "" {
		return fresh.Status.Subnet, Step{}, nil
	}
	vpc, err := netip.ParsePrefix(tenant.Spec.Network.VPCCIDR)
	if err != nil {
		return "", Step{}, err
	}
	var subnets networkv1.SubnetList
	var projects iamv1.ProjectList
	if err := errors.Join(r.Reader.List(ctx, &subnets), r.Reader.List(ctx, &projects)); err != nil {
		return "", Step{}, err
	}
	next, err := NextFreeSubnet(vpc, usedCIDRs(tenant.Name, subnets.Items, projects.Items))
	if errors.Is(err, ErrNoFreeSubnet) {
		return "", Step{Reason: ReasonCIDRExhausted, Message: err.Error()}, nil
	}
	if err != nil {
		return "", Step{}, err
	}
	base := fresh.DeepCopy()
	fresh.Status.Subnet = next.String()
	patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	if err := r.Client.Status().Patch(ctx, &fresh, patch, client.FieldOwner(iamv1.TenancyFieldManager)); err != nil {
		return "", Step{}, err
	}
	return next.String(), Step{}, nil
}

func (r *ProjectReconciler) observeSubnet(ctx context.Context, desired networkv1.Subnet) *networkv1.Subnet {
	var subnet networkv1.Subnet
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(&desired), &subnet); err != nil {
		return nil
	}
	return &subnet
}
