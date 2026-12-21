package http01proxy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	operatorv1 "github.com/openshift/api/operator/v1"

	v1alpha1 "github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
)

// errRemovalBlockedByNodeDisruptionPolicy marks a cleanUp that left the
// MachineConfig in place because removing it would degrade the
// MachineConfigPool (see machineConfigRemovalBlocker).
var errRemovalBlockedByNodeDisruptionPolicy = errors.New("MachineConfig removal blocked by node disruption policy")

func isRemovalBlocked(err error) bool {
	return errors.Is(err, errRemovalBlockedByNodeDisruptionPolicy)
}

// machineConfigRemovalBlocker reports whether removing the MachineConfig now
// would leave the master MachineConfigPool degraded, and if so returns a
// message telling the admin which node disruption policy entries to remove.
//
// When a MachineConfig is removed, the Machine Config Daemon looks up a
// node disruption policy for every file and unit that changed: here, the
// nftables rules file and the systemd unit. If either has no policy, the
// MCD reboots the node, and the reboot removes the rules. If both have a
// policy and neither asks for a reboot, the MCD deletes both files and then
// runs the policy actions instead. A Restart of the unit then fails: first
// because ExecStart cannot read the deleted rules file, and, after a
// DaemonReload, because the unit no longer exists. The MCD rolls the node
// back, marks it Degraded and retries forever. Without a Restart, the unit is
// never stopped, and the DNAT rules stay active until the next reboot.
//
// The matching mirrors the MCD: a file policy applies to its exact path or
// to any path below it (the longest match wins), and a unit policy applies
// to its exact unit name. It reads the policies from status, which is what
// the MCD acts on; status trails spec by up to a few minutes.
//
// A cluster without the MachineConfiguration API has no node disruption
// policies, so removal is not blocked.
func (r *Reconciler) machineConfigRemovalBlocker(ctx context.Context) (string, error) {
	mc := &operatorv1.MachineConfiguration{}
	if err := r.mcReader.Get(ctx, types.NamespacedName{Name: machineConfigurationName}, mc); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to get machineconfigurations.operator.openshift.io %q to check node disruption policies: %w", machineConfigurationName, err)
	}

	policies := mc.Status.NodeDisruptionPolicyStatus.ClusterPolicies

	filePolicyPath, fileActions, fileMatched := closestFilePolicy(nftRulesFilePath, policies.Files)
	if !fileMatched {
		return "", nil
	}
	unitActions, unitMatched := unitPolicy(dnatUnitName, policies.Units)
	if !unitMatched {
		return "", nil
	}
	if hasRebootAction(fileActions) || hasRebootAction(unitActions) {
		return "", nil
	}

	return fmt.Sprintf(
		"MachineConfig %s was not removed: machineconfigurations.operator.openshift.io/%s has node disruption policies "+
			"for file %s (actions: %s) and unit %s (actions: %s). Removing the MachineConfig with these policies "+
			"degrades the master MachineConfigPool. Remove these entries from spec.nodeDisruptionPolicy; "+
			"the MachineConfig is then removed and control plane nodes reboot",
		machineConfigName, machineConfigurationName,
		filePolicyPath, actionTypes(fileActions), dnatUnitName, actionTypes(unitActions),
	), nil
}

// closestFilePolicy returns the policy whose path is path itself or the
// longest parent directory of path, like the MCD's
// FindClosestFilePolicyPathMatch.
func closestFilePolicy(path string, files []operatorv1.NodeDisruptionPolicyStatusFile) (string, []operatorv1.NodeDisruptionPolicyStatusAction, bool) {
	var (
		matchPath    string
		matchActions []operatorv1.NodeDisruptionPolicyStatusAction
		matched      bool
	)
	for _, f := range files {
		if f.Path != path && !strings.HasPrefix(path, strings.TrimSuffix(f.Path, "/")+"/") {
			continue
		}
		if !matched || len(f.Path) > len(matchPath) {
			matchPath, matchActions, matched = f.Path, f.Actions, true
		}
	}
	return matchPath, matchActions, matched
}

func unitPolicy(name string, units []operatorv1.NodeDisruptionPolicyStatusUnit) ([]operatorv1.NodeDisruptionPolicyStatusAction, bool) {
	i := slices.IndexFunc(units, func(u operatorv1.NodeDisruptionPolicyStatusUnit) bool { return string(u.Name) == name })
	if i < 0 {
		return nil, false
	}
	return units[i].Actions, true
}

func hasRebootAction(actions []operatorv1.NodeDisruptionPolicyStatusAction) bool {
	return slices.ContainsFunc(actions, func(a operatorv1.NodeDisruptionPolicyStatusAction) bool {
		return a.Type == operatorv1.RebootStatusAction
	})
}

func actionTypes(actions []operatorv1.NodeDisruptionPolicyStatusAction) string {
	if len(actions) == 0 {
		return "none"
	}
	names := make([]string, 0, len(actions))
	for _, a := range actions {
		names = append(names, string(a.Type))
	}
	return strings.Join(names, ", ")
}

// setCleanUpBlockedCondition reports a blocked deletion in the Ready
// condition. Unlike HandleReconcileResult, it also rewrites the message when
// only the message changed, so Ready names the blocking policies even if an
// earlier failure already left it False/Progressing. It writes status only
// when something changed.
func (r *Reconciler) setCleanUpBlockedCondition(ctx context.Context, proxy *v1alpha1.HTTP01Proxy, blockedErr error) error {
	msg := fmt.Sprintf("deletion is waiting: %v", blockedErr)
	changed := proxy.Status.SetCondition(v1alpha1.Degraded, metav1.ConditionFalse, v1alpha1.ReasonReady, "")
	if proxy.Status.SetCondition(v1alpha1.Ready, metav1.ConditionFalse, v1alpha1.ReasonInProgress, msg) {
		changed = true
	} else if ready := proxy.Status.GetCondition(v1alpha1.Ready); ready.Message != msg {
		ready.Message = msg
		changed = true
	}
	if !changed {
		return nil
	}
	return r.updateStatus(ctx, proxy)
}
