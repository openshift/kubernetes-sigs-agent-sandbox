// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controllers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	admissionregv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sversion "k8s.io/apimachinery/pkg/util/version"
	configv1 "github.com/openshift/api/config/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	sandboxVAPName    = "osc-sandbox-require-controller-identity"
	operatorNamespace = "agent-sandbox-system"
	controllerSAName  = "agent-sandbox-controller"
)

// VAPSupportState tracks OCP version detection for the admission policy.
type VAPSupportState int

const (
	// VAPSupportUnknown means the OCP version has not been detected yet.
	VAPSupportUnknown VAPSupportState = iota
	// VAPSupportYes means the VAP API is available (OCP >= 4.17): the policy
	// is created and reconciled.
	VAPSupportYes
	// VAPSupportNo means the VAP API is not served (OCP < 4.17): the policy
	// is not created and leftovers are removed.
	VAPSupportNo
)

// IsVAPSupported reports whether the Sandbox admission policy should be
// enforced on the given OCP version: >= 4.17. Below 4.17 the VAP API is not
// served. There is no upper bound: OLMv0 role aggregation stays active on
// clusters that upgrade past 5.1 until an administrator applies the OLMConfig
// change, and an unneeded policy is harmless.
func IsVAPSupported(ocpVersion string) bool {
	v, err := k8sversion.ParseGeneric(ocpVersion)
	if err != nil {
		return false
	}
	return v.AtLeast(k8sversion.MajorMinor(4, 17))
}

// getOCPVersion reads the ClusterVersion CR and returns a "major.minor"
// string. On non-OCP clusters the CRD is not served and the call returns
// an error.
func getOCPVersion(ctx context.Context, cl client.Client) (string, error) {
	cv := &configv1.ClusterVersion{}
	if err := cl.Get(ctx, client.ObjectKey{Name: "version"}, cv); err != nil {
		return "", fmt.Errorf("reading ClusterVersion: %w", err)
	}
	parts := strings.Split(cv.Status.Desired.Version, ".")
	if len(parts) < 2 {
		return "", fmt.Errorf("unexpected ClusterVersion format: %q", cv.Status.Desired.Version)
	}
	return parts[0] + "." + parts[1], nil
}

// renderSandboxVAP renders the policy and binding that restrict Sandbox and
// SandboxTemplate writes to the operator's controller identity.
func renderSandboxVAP() (*admissionregv1.ValidatingAdmissionPolicy, *admissionregv1.ValidatingAdmissionPolicyBinding) {
	failClosed := admissionregv1.Fail
	reason := metav1.StatusReasonForbidden

	policy := &admissionregv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxVAPName},
		Spec: admissionregv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &failClosed,
			MatchConstraints: &admissionregv1.MatchResources{
				ResourceRules: []admissionregv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionregv1.RuleWithOperations{
							Rule: admissionregv1.Rule{
								APIGroups:   []string{"agents.x-k8s.io"},
								APIVersions: []string{"v1beta1"},
								Resources:   []string{"sandboxes"},
							},
							Operations: []admissionregv1.OperationType{
								admissionregv1.Create,
								admissionregv1.Update,
							},
						},
					},
					{
						RuleWithOperations: admissionregv1.RuleWithOperations{
							Rule: admissionregv1.Rule{
								APIGroups:   []string{"extensions.agents.x-k8s.io"},
								APIVersions: []string{"v1beta1"},
								Resources:   []string{"sandboxtemplates"},
							},
							Operations: []admissionregv1.OperationType{
								admissionregv1.Create,
								admissionregv1.Update,
							},
						},
					},
				},
			},
			Variables: []admissionregv1.Variable{
				{
					Name: "isController",
					Expression: fmt.Sprintf(
						"request.userInfo.username == %q",
						fmt.Sprintf("system:serviceaccount:%s:%s", operatorNamespace, controllerSAName),
					),
				},
				{
					// nodes/update is a cluster-privileged proxy for
					// cluster-admin; every holder can author Sandboxes.
					Name:       "isClusterAdmin",
					Expression: "authorizer.group('').resource('nodes').check('update').allowed()",
				},
				{
					// Spec-preserving updates are allowed for any identity:
					// the garbage collector maintains ownerReferences with
					// credentials that vary by cluster variant, and stuck
					// finalizers must be strippable on managed clusters
					// without cluster-admin. The CEL && short-circuits, so
					// oldObject is never dereferenced on CREATE.
					Name: "metadataOnlyUpdate",
					Expression: "request.operation == 'UPDATE' && " +
						"object.spec == oldObject.spec && " +
						"(has(object.metadata.labels) ? object.metadata.labels : {}) == (has(oldObject.metadata.labels) ? oldObject.metadata.labels : {}) && " +
						"(has(object.metadata.annotations) ? object.metadata.annotations : {}) == (has(oldObject.metadata.annotations) ? oldObject.metadata.annotations : {})",
				},
			},
			Validations: []admissionregv1.Validation{
				{
					Expression: "variables.isController || variables.isClusterAdmin || variables.metadataOnlyUpdate",
					Reason:     &reason,
					MessageExpression: `"Creating a Sandbox or SandboxTemplate or changing its spec ` +
						`is restricted to the agent-sandbox controller and cluster ` +
						`administrators."`,
				},
			},
		},
	}

	binding := &admissionregv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxVAPName},
		Spec: admissionregv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: sandboxVAPName,
			ValidationActions: []admissionregv1.ValidationAction{
				admissionregv1.Deny,
				admissionregv1.Audit,
			},
		},
	}

	return policy, binding
}

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=create;list;watch
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resourceNames=osc-sandbox-require-controller-identity,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=get;update;delete
// +kubebuilder:rbac:groups=config.openshift.io,resources=clusterversions,verbs=get;list;watch

// VAPReconciler manages the ValidatingAdmissionPolicy that restricts Sandbox
// and SandboxTemplate writes to the operator's controller identity.
type VAPReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	VAPSupport VAPSupportState
}

// Reconcile re-ensures the admission policy objects on any change, correcting
// drift from the desired state.
func (r *VAPReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	if err := r.ensureSandboxVAP(ctx); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// SetupWithManager registers the VAPReconciler with the manager. It watches
// the managed admission policy objects so that external changes (drift) trigger
// a reconcile that restores the desired state.
func (r *VAPReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Map any change to the managed VAP objects to a fixed reconcile key so
	// ensureSandboxVAP re-converges the desired state.
	mapToFixed := handler.EnqueueRequestsFromMapFunc(
		func(_ context.Context, obj client.Object) []reconcile.Request {
			if obj.GetName() != sandboxVAPName {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: sandboxVAPName}}}
		},
	)

	return ctrl.NewControllerManagedBy(mgr).
		Named("vap").
		Watches(&admissionregv1.ValidatingAdmissionPolicy{}, mapToFixed).
		Watches(&admissionregv1.ValidatingAdmissionPolicyBinding{}, mapToFixed).
		Complete(r)
}

// ensureSandboxVAP detects the OCP version and creates or updates the
// admission policy objects. On non-OCP clusters, this is a silent no-op.
func (r *VAPReconciler) ensureSandboxVAP(ctx context.Context) error {
	logger := log.FromContext(ctx)

	if r.VAPSupport == VAPSupportUnknown {
		ocpVersion, err := getOCPVersion(ctx, r.Client)
		if err != nil {
			// On non-OCP clusters the ClusterVersion CRD is not served.
			// Treat this as "not on OCP" and skip the policy silently.
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				r.VAPSupport = VAPSupportNo
				logger.V(4).Info("ClusterVersion not available; Sandbox admission policy is not applicable")
				return nil
			}
			return fmt.Errorf("detecting the OpenShift version for the Sandbox admission policy: %w", err)
		}
		if IsVAPSupported(ocpVersion) {
			r.VAPSupport = VAPSupportYes
		} else {
			r.VAPSupport = VAPSupportNo
			logger.Info("OCP version is below the Sandbox admission policy enforcement threshold",
				"detectedVersion", ocpVersion)
		}
	}

	if r.VAPSupport == VAPSupportNo {
		if err := deleteSandboxVAPObjects(ctx, r.Client); err != nil {
			return fmt.Errorf("removing the Sandbox admission policy on unsupported OCP: %w", err)
		}
		return nil
	}

	policy, binding := renderSandboxVAP()

	desiredPolicySpec := policy.Spec
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, policy, func() error {
		policy.Spec = desiredPolicySpec
		return nil
	})
	if err != nil {
		return fmt.Errorf("ensuring the Sandbox admission policy %s: %w", sandboxVAPName, err)
	}

	desiredBindingSpec := binding.Spec
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, binding, func() error {
		binding.Spec = desiredBindingSpec
		return nil
	})
	if err != nil {
		return fmt.Errorf("ensuring the Sandbox admission policy binding %s: %w", sandboxVAPName, err)
	}

	return nil
}

// deleteSandboxVAPObjects removes the managed admission policy objects.
// Used on the VAPSupportNo path so leftovers are cleaned at reconcile time,
// not only at uninstall.
func deleteSandboxVAPObjects(ctx context.Context, cl client.Client) error {
	objs := []client.Object{
		&admissionregv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: sandboxVAPName}},
		&admissionregv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: sandboxVAPName}},
	}
	var errs []error
	for _, obj := range objs {
		if err := cl.Delete(ctx, obj); err != nil &&
			!apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			errs = append(errs, fmt.Errorf("deleting %s %s: %w",
				obj.GetObjectKind().GroupVersionKind().Kind, sandboxVAPName, err))
		}
	}
	return errors.Join(errs...)
}

// CleanupSandboxVAPOnShutdown removes the admission policy and binding on
// operator uninstall. Since there is no singleton CR with owner references,
// this explicit cleanup function covers the uninstall path.
func CleanupSandboxVAPOnShutdown(ctx context.Context, cl client.Client) error {
	return deleteSandboxVAPObjects(ctx, cl)
}
