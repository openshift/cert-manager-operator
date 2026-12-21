package http01proxy

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1 "github.com/openshift/api/config/v1"
	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"
	operatorv1 "github.com/openshift/api/operator/v1"

	v1alpha1 "github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/common/fakes"
)

var machineConfigurationGR = schema.GroupResource{Group: "operator.openshift.io", Resource: "machineconfigurations"}

func restartAction(service string) operatorv1.NodeDisruptionPolicyStatusAction {
	return operatorv1.NodeDisruptionPolicyStatusAction{
		Type:    operatorv1.RestartStatusAction,
		Restart: &operatorv1.RestartService{ServiceName: operatorv1.NodeDisruptionPolicyServiceName(service)},
	}
}

func action(t operatorv1.NodeDisruptionPolicyStatusActionType) operatorv1.NodeDisruptionPolicyStatusAction {
	return operatorv1.NodeDisruptionPolicyStatusAction{Type: t}
}

func filePolicy(path string, actions ...operatorv1.NodeDisruptionPolicyStatusAction) operatorv1.NodeDisruptionPolicyStatusFile {
	return operatorv1.NodeDisruptionPolicyStatusFile{Path: path, Actions: actions}
}

func unitPolicyEntry(name string, actions ...operatorv1.NodeDisruptionPolicyStatusAction) operatorv1.NodeDisruptionPolicyStatusUnit {
	return operatorv1.NodeDisruptionPolicyStatusUnit{Name: operatorv1.NodeDisruptionPolicyServiceName(name), Actions: actions}
}

// documentedPolicies are the node disruption policies from the (withdrawn)
// HTTP01Proxy docs; removing the MachineConfig with them in place left the
// master pool degraded on a 4.22 cluster.
func documentedPolicies() operatorv1.NodeDisruptionPolicyClusterStatus {
	return operatorv1.NodeDisruptionPolicyClusterStatus{
		Files: []operatorv1.NodeDisruptionPolicyStatusFile{
			filePolicy("/etc/containers/registries.conf", action(operatorv1.SpecialStatusAction)),
			filePolicy(nftRulesFilePath, restartAction(dnatUnitName)),
		},
		Units: []operatorv1.NodeDisruptionPolicyStatusUnit{
			unitPolicyEntry(dnatUnitName, action(operatorv1.DaemonReloadStatusAction), restartAction(dnatUnitName)),
		},
	}
}

// machineConfigurationGet returns a Get stub that serves the cluster
// MachineConfiguration with the given policies in status, and the managed
// MachineConfig as existing.
func machineConfigurationGet(policies operatorv1.NodeDisruptionPolicyClusterStatus) func(context.Context, client.ObjectKey, client.Object) error {
	return func(_ context.Context, key client.ObjectKey, obj client.Object) error {
		switch o := obj.(type) {
		case *mcfgv1.MachineConfig:
			o.SetName(key.Name)
			return nil
		case *operatorv1.MachineConfiguration:
			if key.Name != machineConfigurationName {
				return fmt.Errorf("Get MachineConfiguration %q, want %q", key.Name, machineConfigurationName)
			}
			o.SetName(key.Name)
			o.Status.NodeDisruptionPolicyStatus.ClusterPolicies = policies
			return nil
		default:
			return fmt.Errorf("unexpected Get for %T", obj)
		}
	}
}

func TestMachineConfigRemovalBlocker(t *testing.T) {
	tests := []struct {
		name        string
		policies    operatorv1.NodeDisruptionPolicyClusterStatus
		wantBlocked bool
		wantInMsg   []string
	}{
		{
			name: "no policies",
		},
		{
			name:        "documented file and unit policies block removal",
			policies:    documentedPolicies(),
			wantBlocked: true,
			wantInMsg: []string{
				machineConfigName,
				"file " + nftRulesFilePath + " (actions: Restart)",
				"unit " + dnatUnitName + " (actions: DaemonReload, Restart)",
				"spec.nodeDisruptionPolicy",
			},
		},
		{
			name: "file policy only: unit change reboots",
			policies: operatorv1.NodeDisruptionPolicyClusterStatus{
				Files: []operatorv1.NodeDisruptionPolicyStatusFile{filePolicy(nftRulesFilePath, restartAction(dnatUnitName))},
			},
		},
		{
			name: "unit policy only: file change reboots",
			policies: operatorv1.NodeDisruptionPolicyClusterStatus{
				Units: []operatorv1.NodeDisruptionPolicyStatusUnit{unitPolicyEntry(dnatUnitName, restartAction(dnatUnitName))},
			},
		},
		{
			name: "policy on a parent directory matches the rules file",
			policies: operatorv1.NodeDisruptionPolicyClusterStatus{
				Files: []operatorv1.NodeDisruptionPolicyStatusFile{filePolicy("/etc/sysconfig", action(operatorv1.NoneStatusAction))},
				Units: []operatorv1.NodeDisruptionPolicyStatusUnit{unitPolicyEntry(dnatUnitName, action(operatorv1.DaemonReloadStatusAction))},
			},
			wantBlocked: true,
			wantInMsg:   []string{"file /etc/sysconfig (actions: None)", "(actions: DaemonReload)"},
		},
		{
			name: "parent directory with trailing slash matches",
			policies: operatorv1.NodeDisruptionPolicyClusterStatus{
				Files: []operatorv1.NodeDisruptionPolicyStatusFile{filePolicy("/etc/sysconfig/", action(operatorv1.NoneStatusAction))},
				Units: []operatorv1.NodeDisruptionPolicyStatusUnit{unitPolicyEntry(dnatUnitName, action(operatorv1.NoneStatusAction))},
			},
			wantBlocked: true,
		},
		{
			name: "longest file match wins",
			policies: operatorv1.NodeDisruptionPolicyClusterStatus{
				Files: []operatorv1.NodeDisruptionPolicyStatusFile{
					filePolicy("/etc/sysconfig", action(operatorv1.NoneStatusAction)),
					filePolicy(nftRulesFilePath, action(operatorv1.RebootStatusAction)),
				},
				Units: []operatorv1.NodeDisruptionPolicyStatusUnit{unitPolicyEntry(dnatUnitName, restartAction(dnatUnitName))},
			},
		},
		{
			name: "string prefix that is not a parent directory does not match",
			policies: operatorv1.NodeDisruptionPolicyClusterStatus{
				Files: []operatorv1.NodeDisruptionPolicyStatusFile{filePolicy("/etc/sys", action(operatorv1.NoneStatusAction))},
				Units: []operatorv1.NodeDisruptionPolicyStatusUnit{unitPolicyEntry(dnatUnitName, action(operatorv1.NoneStatusAction))},
			},
		},
		{
			name: "None policies block removal: the unit is never stopped",
			policies: operatorv1.NodeDisruptionPolicyClusterStatus{
				Files: []operatorv1.NodeDisruptionPolicyStatusFile{filePolicy(nftRulesFilePath, action(operatorv1.NoneStatusAction))},
				Units: []operatorv1.NodeDisruptionPolicyStatusUnit{unitPolicyEntry(dnatUnitName, action(operatorv1.NoneStatusAction))},
			},
			wantBlocked: true,
		},
		{
			name: "explicit Reboot on the unit does not block",
			policies: operatorv1.NodeDisruptionPolicyClusterStatus{
				Files: []operatorv1.NodeDisruptionPolicyStatusFile{filePolicy(nftRulesFilePath, restartAction(dnatUnitName))},
				Units: []operatorv1.NodeDisruptionPolicyStatusUnit{unitPolicyEntry(dnatUnitName, action(operatorv1.RebootStatusAction))},
			},
		},
		{
			name: "policy for another unit does not match",
			policies: operatorv1.NodeDisruptionPolicyClusterStatus{
				Files: []operatorv1.NodeDisruptionPolicyStatusFile{filePolicy(nftRulesFilePath, restartAction(dnatUnitName))},
				Units: []operatorv1.NodeDisruptionPolicyStatusUnit{unitPolicyEntry("iri-registry.service", restartAction("iri-registry.service"))},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &fakes.FakeCtrlClient{}
			fakeClient.GetCalls(machineConfigurationGet(tt.policies))
			r := newTestReconciler(fakeClient)

			msg, err := r.machineConfigRemovalBlocker(context.Background())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if blocked := msg != ""; blocked != tt.wantBlocked {
				t.Fatalf("blocked = %v (message %q), want %v", blocked, msg, tt.wantBlocked)
			}
			for _, want := range tt.wantInMsg {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q does not contain %q", msg, want)
				}
			}
		})
	}
}

func TestMachineConfigRemovalBlockerGetErrors(t *testing.T) {
	tests := []struct {
		name    string
		getErr  error
		wantErr bool
	}{
		{
			name:   "MachineConfiguration not found",
			getErr: errors.NewNotFound(machineConfigurationGR, machineConfigurationName),
		},
		{
			name: "MachineConfiguration API not served",
			getErr: &meta.NoKindMatchError{
				GroupKind:        schema.GroupKind{Group: "operator.openshift.io", Kind: "MachineConfiguration"},
				SearchedVersions: []string{"v1"},
			},
		},
		{
			name:    "other errors fail closed",
			getErr:  errors.NewForbidden(machineConfigurationGR, machineConfigurationName, fmt.Errorf("denied")),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := &fakes.FakeCtrlClient{}
			fakeClient.GetReturns(tt.getErr)
			r := newTestReconciler(fakeClient)

			msg, err := r.machineConfigRemovalBlocker(context.Background())
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if msg != "" {
				t.Errorf("message = %q, want empty", msg)
			}
		})
	}
}

func TestCleanUpBlockedByNodeDisruptionPolicy(t *testing.T) {
	fakeClient := &fakes.FakeCtrlClient{}
	fakeClient.GetCalls(machineConfigurationGet(documentedPolicies()))
	recorder := record.NewFakeRecorder(10)
	r := newTestReconciler(fakeClient)
	r.eventRecorder = recorder

	err := r.cleanUp(context.Background(), testProxy())
	if !isRemovalBlocked(err) {
		t.Fatalf("cleanUp error = %v, want a removal-blocked error", err)
	}
	if n := fakeClient.DeleteCallCount(); n != 0 {
		t.Errorf("Delete called %d times; the MachineConfig must stay while the policies are in place", n)
	}
	select {
	case ev := <-recorder.Events:
		if !strings.HasPrefix(ev, "Warning CleanUpBlocked ") || !strings.Contains(ev, dnatUnitName) {
			t.Errorf("event = %q, want a CleanUpBlocked warning naming %s", ev, dnatUnitName)
		}
	default:
		t.Error("expected a CleanUpBlocked event")
	}
}

func TestCleanUpCheckErrorKeepsMachineConfig(t *testing.T) {
	fakeClient := &fakes.FakeCtrlClient{}
	fakeClient.GetReturns(fmt.Errorf("api server unavailable"))
	r := newTestReconciler(fakeClient)

	err := r.cleanUp(context.Background(), testProxy())
	if err == nil || isRemovalBlocked(err) {
		t.Fatalf("cleanUp error = %v, want a plain error", err)
	}
	if n := fakeClient.DeleteCallCount(); n != 0 {
		t.Errorf("Delete called %d times; cleanUp must not delete when it cannot check the policies", n)
	}
}

func TestReconcileDeletionBlockedByNodeDisruptionPolicy(t *testing.T) {
	fakeClient := &fakes.FakeCtrlClient{}
	now := metav1.Now()
	policyGet := machineConfigurationGet(documentedPolicies())
	fakeClient.GetCalls(func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
		if proxy, ok := obj.(*v1alpha1.HTTP01Proxy); ok {
			proxy.SetName(http01proxyObjectName)
			proxy.DeletionTimestamp = &now
			proxy.Finalizers = []string{finalizer}
			return nil
		}
		return policyGet(ctx, key, obj)
	})

	r := newTestReconciler(fakeClient)

	result, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: http01proxyObjectName},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.RequeueAfter != defaultRequeueTime {
		t.Errorf("RequeueAfter = %v, want %v", result.RequeueAfter, defaultRequeueTime)
	}
	if n := fakeClient.DeleteCallCount(); n != 0 {
		t.Errorf("Delete called %d times, want 0", n)
	}
	if n := fakeClient.UpdateWithRetryCallCount(); n != 0 {
		t.Errorf("UpdateWithRetry called %d times; the finalizer must stay", n)
	}

	ready := lastStatusCondition(t, fakeClient, v1alpha1.Ready)
	if ready == nil {
		t.Fatal("expected a Ready condition in a status update")
	}
	if ready.Status != metav1.ConditionFalse {
		t.Errorf("Ready = %s, want False", ready.Status)
	}
	for _, want := range []string{"node disruption polic", dnatUnitName, "spec.nodeDisruptionPolicy"} {
		if !strings.Contains(ready.Message, want) {
			t.Errorf("Ready message %q does not contain %q", ready.Message, want)
		}
	}
}

func TestReconcileHTTP01ProxyDeploymentValidationFailureBlockedByNodeDisruptionPolicy(t *testing.T) {
	fakeClient := &fakes.FakeCtrlClient{}
	policyGet := machineConfigurationGet(documentedPolicies())
	fakeClient.GetCalls(func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
		if infra, ok := obj.(*configv1.Infrastructure); ok {
			infra.SetName("cluster")
			infra.Status.PlatformStatus = &configv1.PlatformStatus{Type: configv1.NonePlatformType}
			return nil
		}
		return policyGet(ctx, key, obj)
	})

	r := &Reconciler{
		CtrlClient:    fakeClient,
		mcReader:      readerFor(fakeClient),
		eventRecorder: record.NewFakeRecorder(10),
		log:           logr.Discard(),
	}

	err := r.reconcileHTTP01ProxyDeployment(context.Background(), testProxy())
	if !isRemovalBlocked(err) {
		t.Fatalf("error = %v, want a removal-blocked error", err)
	}
	if n := fakeClient.DeleteCallCount(); n != 0 {
		t.Errorf("Delete called %d times, want 0", n)
	}
}

// TestRenderedMachineConfigMatchesNodeDisruptionNames keeps nftRulesFilePath
// and dnatUnitName, which the removal check matches against node disruption
// policies, in sync with the MachineConfig template.
func TestRenderedMachineConfigMatchesNodeDisruptionNames(t *testing.T) {
	mc, err := renderMachineConfig(vipFamilies(t, "10.46.97.1", "10.46.97.48"))
	if err != nil {
		t.Fatalf("renderMachineConfig() error: %v", err)
	}

	config := ignitionConfig(t, mc)
	files := config["storage"].(map[string]interface{})["files"].([]interface{})
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1", len(files))
	}
	if path := files[0].(map[string]interface{})["path"]; path != nftRulesFilePath {
		t.Errorf("file path = %v, want %s", path, nftRulesFilePath)
	}

	units := config["systemd"].(map[string]interface{})["units"].([]interface{})
	if len(units) != 1 {
		t.Fatalf("got %d units, want 1", len(units))
	}
	if name := units[0].(map[string]interface{})["name"]; name != dnatUnitName {
		t.Errorf("unit name = %v, want %s", name, dnatUnitName)
	}
	if contents := extractUnitContents(t, mc); !strings.Contains(contents, nftRulesFilePath) {
		t.Errorf("unit does not load %s", nftRulesFilePath)
	}
}

// TestCleanUpSkipsPolicyCheckWithoutMachineConfig: removing a MachineConfig
// that does not exist cannot degrade the pool, so matching policies must not
// hold up cleanup (for example a CR that never got past platform validation).
func TestCleanUpSkipsPolicyCheckWithoutMachineConfig(t *testing.T) {
	for name, absentErr := range map[string]error{
		"not found": errors.NewNotFound(machineConfigGR, machineConfigName),
		"API not served": &meta.NoKindMatchError{
			GroupKind:        schema.GroupKind{Group: "machineconfiguration.openshift.io", Kind: "MachineConfig"},
			SearchedVersions: []string{"v1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fakeClient := &fakes.FakeCtrlClient{}
			policyGet := machineConfigurationGet(documentedPolicies())
			fakeClient.GetCalls(func(ctx context.Context, key client.ObjectKey, obj client.Object) error {
				if _, ok := obj.(*mcfgv1.MachineConfig); ok {
					return absentErr
				}
				return policyGet(ctx, key, obj)
			})
			r := newTestReconciler(fakeClient)

			if err := r.cleanUp(context.Background(), testProxy()); err != nil {
				t.Fatalf("cleanUp error = %v, want nil", err)
			}
			for i := range fakeClient.GetCallCount() {
				if _, _, obj := fakeClient.GetArgsForCall(i); obj != nil {
					if _, ok := obj.(*operatorv1.MachineConfiguration); ok {
						t.Error("read the MachineConfiguration although there is no MachineConfig to remove")
					}
				}
			}
		})
	}
}

func TestCleanUpMachineConfigGetErrorKeepsMachineConfig(t *testing.T) {
	fakeClient := &fakes.FakeCtrlClient{}
	fakeClient.GetCalls(func(_ context.Context, _ client.ObjectKey, obj client.Object) error {
		if _, ok := obj.(*mcfgv1.MachineConfig); ok {
			return fmt.Errorf("api server unavailable")
		}
		return nil
	})
	r := newTestReconciler(fakeClient)

	if err := r.cleanUp(context.Background(), testProxy()); err == nil || isRemovalBlocked(err) {
		t.Fatalf("cleanUp error = %v, want a plain error", err)
	}
	if n := fakeClient.DeleteCallCount(); n != 0 {
		t.Errorf("Delete called %d times, want 0", n)
	}
}

func TestSetCleanUpBlockedCondition(t *testing.T) {
	blocked := fmt.Errorf("%w: remove the entries", errRemovalBlockedByNodeDisruptionPolicy)
	wantMsg := "deletion is waiting: " + blocked.Error()

	t.Run("replaces an earlier message with the same status and reason", func(t *testing.T) {
		fakeClient := &fakes.FakeCtrlClient{}
		r := newTestReconciler(fakeClient)
		proxy := testProxy()
		proxy.Status.SetCondition(v1alpha1.Degraded, metav1.ConditionFalse, v1alpha1.ReasonReady, "")
		proxy.Status.SetCondition(v1alpha1.Ready, metav1.ConditionFalse, v1alpha1.ReasonInProgress, "reconciliation failed, retrying: an earlier MachineConfig error")
		fakeClient.GetCalls(func(_ context.Context, _ client.ObjectKey, obj client.Object) error {
			proxy.DeepCopyInto(obj.(*v1alpha1.HTTP01Proxy))
			return nil
		})

		if err := r.setCleanUpBlockedCondition(context.Background(), proxy, blocked); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		ready := lastStatusCondition(t, fakeClient, v1alpha1.Ready)
		if ready == nil || ready.Message != wantMsg {
			t.Fatalf("Ready = %+v, want message %q", ready, wantMsg)
		}
	})

	t.Run("does not write status when nothing changed", func(t *testing.T) {
		fakeClient := &fakes.FakeCtrlClient{}
		r := newTestReconciler(fakeClient)
		proxy := testProxy()
		proxy.Status.SetCondition(v1alpha1.Degraded, metav1.ConditionFalse, v1alpha1.ReasonReady, "")
		proxy.Status.SetCondition(v1alpha1.Ready, metav1.ConditionFalse, v1alpha1.ReasonInProgress, wantMsg)

		if err := r.setCleanUpBlockedCondition(context.Background(), proxy, blocked); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if n := fakeClient.StatusUpdateCallCount(); n != 0 {
			t.Errorf("StatusUpdate called %d times, want 0", n)
		}
	})
}
