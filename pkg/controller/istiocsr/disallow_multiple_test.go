package istiocsr

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/cert-manager-operator/api/operator/v1alpha1"
	"github.com/openshift/cert-manager-operator/pkg/controller/istiocsr/fakes"
)

func TestDisallowMultipleIstioCSRInstances_AllowedNamespaceGate(t *testing.T) {
	earlier := metav1.NewTime(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	later := metav1.NewTime(time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC))

	tests := []struct {
		name             string
		allowedNamespace string
		current          *v1alpha1.IstioCSR
		peers            []v1alpha1.IstioCSR
		wantErr          bool
		wantMultiple     bool
		wantRejectAnn    bool
	}{
		{
			name:             "earlier disallowed without image does not block allowed CR",
			allowedNamespace: testIstioCSRNamespace,
			current: func() *v1alpha1.IstioCSR {
				c := testIstioCSR()
				c.CreationTimestamp = later
				return c
			}(),
			peers: []v1alpha1.IstioCSR{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "disallowed",
						Namespace:         "other-ns",
						CreationTimestamp: earlier,
					},
				},
			},
			wantErr:       false,
			wantRejectAnn: false,
		},
		{
			name:             "earlier grandfathered peer with image still blocks",
			allowedNamespace: testIstioCSRNamespace,
			current: func() *v1alpha1.IstioCSR {
				c := testIstioCSR()
				c.CreationTimestamp = later
				return c
			}(),
			peers: []v1alpha1.IstioCSR{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "grandfathered",
						Namespace:         "other-ns",
						CreationTimestamp: earlier,
					},
					Status: v1alpha1.IstioCSRStatus{
						IstioCSRImage: "registry.example/istiocsr:latest",
					},
				},
			},
			wantErr:       true,
			wantMultiple:  true,
			wantRejectAnn: true,
		},
		{
			name:             "earlier peer in allowed namespace still blocks even without image",
			allowedNamespace: testIstioCSRNamespace,
			current: func() *v1alpha1.IstioCSR {
				c := testIstioCSR()
				c.Name = "second"
				c.Namespace = "other-ns"
				c.CreationTimestamp = later
				c.Status.IstioCSRImage = "registry.example/istiocsr:latest"
				return c
			}(),
			peers: []v1alpha1.IstioCSR{
				func() v1alpha1.IstioCSR {
					p := *testIstioCSR()
					p.CreationTimestamp = earlier
					return p
				}(),
			},
			wantErr:       true,
			wantMultiple:  true,
			wantRejectAnn: true,
		},
		{
			name:             "current is earlier eligible winner proceeds despite later peer",
			allowedNamespace: testIstioCSRNamespace,
			current: func() *v1alpha1.IstioCSR {
				c := testIstioCSR()
				c.CreationTimestamp = earlier
				return c
			}(),
			peers: []v1alpha1.IstioCSR{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "later",
						Namespace:         "other-ns",
						CreationTimestamp: later,
					},
					Status: v1alpha1.IstioCSRStatus{
						IstioCSRImage: "registry.example/istiocsr:latest",
					},
				},
			},
			wantErr:       false,
			wantRejectAnn: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testReconciler(t)
			r.admissionPolicy.AllowedNamespace = tt.allowedNamespace

			all := append([]v1alpha1.IstioCSR{*tt.current}, tt.peers...)
			var updated *v1alpha1.IstioCSR
			mock := &fakes.FakeCtrlClient{}
			mock.ListCalls(func(ctx context.Context, list client.ObjectList, option ...client.ListOption) error {
				l, ok := list.(*v1alpha1.IstioCSRList)
				require.True(t, ok)
				l.Items = all
				return nil
			})
			mock.StatusUpdateCalls(func(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if o, ok := obj.(*v1alpha1.IstioCSR); ok {
					updated = o.DeepCopy()
				}
				return nil
			})
			mock.UpdateWithRetryCalls(func(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
				if o, ok := obj.(*v1alpha1.IstioCSR); ok {
					updated = o.DeepCopy()
				}
				return nil
			})
			r.ctrlClient = mock

			err := r.disallowMultipleIstioCSRInstances(tt.current.DeepCopy())
			if !tt.wantErr {
				assert.NoError(t, err)
				assert.False(t, containsProcessingRejectedAnnotation(tt.current))
				if updated != nil {
					assert.False(t, containsProcessingRejectedAnnotation(updated))
				}
				return
			}

			require.Error(t, err)
			if tt.wantMultiple {
				assert.True(t, IsMultipleInstanceError(err))
			}
			if tt.wantRejectAnn {
				require.NotNil(t, updated)
				assert.True(t, containsProcessingRejectedAnnotation(updated))
			}
		})
	}
}
