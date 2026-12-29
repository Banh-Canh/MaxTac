package controller

import (
	"context"
	"log/slog"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	vtkiov1alpha1 "github.com/Banh-Canh/maxtac/api/v1alpha1"
	"github.com/Banh-Canh/maxtac/internal/utils/logger"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	logger.InitializeLogger(slog.LevelError)
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := networkingv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add networkingv1: %v", err)
	}
	if err := vtkiov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add vtkiov1alpha1: %v", err)
	}
	return scheme
}

func TestExternalAccess_RefusesToHijackForeignControllerNetworkPolicy(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "svc-a",
			Namespace: "demo",
			Labels:    map[string]string{"app": "a"},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "a"},
			Ports:    []corev1.ServicePort{{Port: 8080, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP}},
		},
	}
	cae := &vtkiov1alpha1.ClusterExternalAccess{
		ObjectMeta: metav1.ObjectMeta{
			Name: "c1",
			UID:  types.UID("uid-cae-1"),
		},
		Spec: vtkiov1alpha1.ClusterExternalAccessSpec{
			ServiceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "a"}},
			Direction:       "Ingress",
			TargetCIDRs:     []string{"10.9.0.0/16"},
		},
	}
	// Namespaced ExternalAccess "cluster-c1" generates the exact same NetworkPolicy name
	// as ClusterExternalAccess "c1": "cluster-c1--demo-svc-a---10-9-0-0-16-ing".
	ea := &vtkiov1alpha1.ExternalAccess{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cluster-c1",
			Namespace: "demo",
			UID:       types.UID("uid-ea-1"),
		},
		Spec: vtkiov1alpha1.ExternalAccessSpec{
			ServiceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "a"}},
			Direction:       "Ingress",
			TargetCIDRs:     []string{"10.9.0.0/16"},
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&vtkiov1alpha1.ClusterExternalAccess{}, &vtkiov1alpha1.ExternalAccess{}).
		WithObjects(svc, cae, ea).
		Build()

	caeRec := &ClusterExternalAccessReconciler{Client: c, Scheme: scheme}
	if _, err := caeRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "c1"}}); err != nil {
		t.Fatalf("CAE reconcile failed: %v", err)
	}

	npKey := types.NamespacedName{Name: "cluster-c1--demo-svc-a---10-9-0-0-16-ing", Namespace: "demo"}
	np := &networkingv1.NetworkPolicy{}
	if err := c.Get(ctx, npKey, np); err != nil {
		t.Fatalf("expected CAE NetworkPolicy: %v", err)
	}
	if !metav1.IsControlledBy(np, cae) {
		t.Fatalf("expected NetworkPolicy controlled by CAE, got owners=%+v", np.OwnerReferences)
	}

	// Reconciling the colliding ExternalAccess must NOT hijack CAE's NetworkPolicy ownerReferences.
	eaRec := &ExternalAccessReconciler{Client: c, Scheme: scheme}
	if _, err := eaRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "cluster-c1", Namespace: "demo"}}); err != nil {
		t.Fatalf("EA reconcile failed: %v", err)
	}

	npAfter := &networkingv1.NetworkPolicy{}
	if err := c.Get(ctx, npKey, npAfter); err != nil {
		t.Fatalf("get NetworkPolicy after EA reconcile: %v", err)
	}
	if !metav1.IsControlledBy(npAfter, cae) || metav1.IsControlledBy(npAfter, ea) {
		t.Fatalf("expected NetworkPolicy to remain controlled solely by CAE, got owners=%+v", npAfter.OwnerReferences)
	}
}

func TestExternalAccess_PrunesStaleNetworkPoliciesOnSpecUpdate(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme(t)

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "svc-r",
			Namespace: "demo",
			Labels:    map[string]string{"app": "r"},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "r"},
			Ports:    []corev1.ServicePort{{Port: 8080, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP}},
		},
	}
	ea := &vtkiov1alpha1.ExternalAccess{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ea-upd",
			Namespace: "demo",
			UID:       types.UID("uid-ea-upd"),
		},
		Spec: vtkiov1alpha1.ExternalAccessSpec{
			ServiceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "r"}},
			Direction:       "Ingress",
			TargetCIDRs:     []string{"10.9.0.0/16"},
		},
	}
	// Foreign NetworkPolicy owned by a different CR must never be deleted by pruning.
	otherEA := &vtkiov1alpha1.ExternalAccess{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-ea",
			Namespace: "demo",
			UID:       types.UID("uid-other-ea"),
		},
	}
	foreignNP := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foreign-np",
			Namespace: "demo",
			Labels:    map[string]string{ExternalAccessOwnerLabel: "ea-upd"},
		},
	}
	if err := controllerutil.SetControllerReference(otherEA, foreignNP, scheme); err != nil {
		t.Fatalf("set foreign ownerRef: %v", err)
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&vtkiov1alpha1.ExternalAccess{}).
		WithObjects(svc, ea, otherEA, foreignNP).
		Build()

	rec := &ExternalAccessReconciler{Client: c, Scheme: scheme}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "ea-upd", Namespace: "demo"}}

	// Initial reconcile creates 10.9 Ingress NetworkPolicy.
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	oldKey := types.NamespacedName{Name: "ea-upd--demo-svc-r---10-9-0-0-16-ing", Namespace: "demo"}
	if err := c.Get(ctx, oldKey, &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("expected initial NetworkPolicy: %v", err)
	}

	// Update targetCIDRs and direction -> stale 10.9 Ingress policy must be pruned.
	if err := c.Get(ctx, req.NamespacedName, ea); err != nil {
		t.Fatalf("get ea: %v", err)
	}
	ea.Spec.TargetCIDRs = []string{"10.8.0.0/16"}
	ea.Spec.Direction = "Egress"
	if err := c.Update(ctx, ea); err != nil {
		t.Fatalf("update ea: %v", err)
	}
	if _, err := rec.Reconcile(ctx, req); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}

	if err := c.Get(ctx, oldKey, &networkingv1.NetworkPolicy{}); !k8serrors.IsNotFound(err) {
		t.Fatalf("expected stale NetworkPolicy %s to be deleted, got err=%v", oldKey.Name, err)
	}
	newKey := types.NamespacedName{Name: "ea-upd--demo-svc-r---10-8-0-0-16-egr", Namespace: "demo"}
	if err := c.Get(ctx, newKey, &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("expected updated NetworkPolicy %s to exist: %v", newKey.Name, err)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: "foreign-np", Namespace: "demo"}, &networkingv1.NetworkPolicy{}); err != nil {
		t.Fatalf("expected foreign-np to remain untouched: %v", err)
	}
}
