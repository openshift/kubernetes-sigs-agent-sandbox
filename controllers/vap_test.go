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
	"fmt"
	"strings"
	"testing"

	configv1 "github.com/openshift/api/config/v1"
	admissionregv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newVAPTestReconciler(t *testing.T, vapSupport VAPSupportState, objs ...client.Object) (*VAPReconciler, client.Client) {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := admissionregv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := configv1.Install(scheme); err != nil {
		t.Fatal(err)
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	r := &VAPReconciler{
		Client:     cl,
		Scheme:     scheme,
		VAPSupport: vapSupport,
	}
	return r, cl
}

// testClusterVersion returns a ClusterVersion CR reporting the given version.
func testClusterVersion(t *testing.T, version string) *configv1.ClusterVersion {
	t.Helper()
	cv := &configv1.ClusterVersion{ObjectMeta: metav1.ObjectMeta{Name: "version"}}
	cv.Status.Desired.Version = version
	return cv
}

func TestIsVAPSupported(t *testing.T) {
	tests := []struct {
		version string
		want    bool
	}{
		{"4.17", true},   // first OCP version with GA ValidatingAdmissionPolicy
		{"4.18.7", true}, // patch versions parse
		{"4.20", true},
		{"4.16", false},   // VAP unavailable
		{"4.12.9", false}, // pre-VAP
		{"5.0", true},     // no upper bound
		{"5.1", true},     // upgraded clusters keep role aggregation
		{"5.2", true},
		{"", false},       // undetected version fails closed
		{"garbage", false},
	}
	for _, tc := range tests {
		if got := IsVAPSupported(tc.version); got != tc.want {
			t.Errorf("IsVAPSupported(%q) = %v, want %v", tc.version, got, tc.want)
		}
	}
}

func TestGetOCPVersion(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    string
		wantErr bool
	}{
		{"simple version", "4.17.3", "4.17", false},
		{"major.minor only", "4.18", "4.18", false},
		{"long version", "5.0.1.2", "5.0", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := configv1.Install(scheme); err != nil {
				t.Fatal(err)
			}
			cv := testClusterVersion(t, tc.version)
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cv).Build()

			got, err := getOCPVersion(context.Background(), cl)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("getOCPVersion() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGetOCPVersionMissing(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := configv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()

	_, err := getOCPVersion(context.Background(), cl)
	if err == nil {
		t.Fatal("expected an error when ClusterVersion is absent")
	}
}

func TestRenderSandboxVAP(t *testing.T) {
	policy, binding := renderSandboxVAP()

	if policy.Name != sandboxVAPName {
		t.Errorf("policy name = %q, want %q", policy.Name, sandboxVAPName)
	}
	if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admissionregv1.Fail {
		t.Error("expected failurePolicy Fail (fail closed)")
	}

	// Verify two resource rules (sandboxes + sandboxtemplates).
	if got := len(policy.Spec.MatchConstraints.ResourceRules); got != 2 {
		t.Fatalf("expected 2 resource rules, got %d", got)
	}

	rule0 := policy.Spec.MatchConstraints.ResourceRules[0]
	if got, want := rule0.APIGroups[0], "agents.x-k8s.io"; got != want {
		t.Errorf("rule[0] apiGroup = %q, want %q", got, want)
	}
	if got, want := rule0.APIVersions[0], "v1beta1"; got != want {
		t.Errorf("rule[0] apiVersion = %q, want %q", got, want)
	}
	if got, want := rule0.Resources[0], "sandboxes"; got != want {
		t.Errorf("rule[0] resource = %q, want %q", got, want)
	}

	rule1 := policy.Spec.MatchConstraints.ResourceRules[1]
	if got, want := rule1.APIGroups[0], "extensions.agents.x-k8s.io"; got != want {
		t.Errorf("rule[1] apiGroup = %q, want %q", got, want)
	}
	if got, want := rule1.Resources[0], "sandboxtemplates"; got != want {
		t.Errorf("rule[1] resource = %q, want %q", got, want)
	}

	// Both rules must have CREATE + UPDATE operations.
	for i, rule := range policy.Spec.MatchConstraints.ResourceRules {
		wantOps := []admissionregv1.OperationType{admissionregv1.Create, admissionregv1.Update}
		if len(rule.Operations) != len(wantOps) {
			t.Fatalf("rule[%d] operations = %v, want %v", i, rule.Operations, wantOps)
		}
		for j, op := range wantOps {
			if rule.Operations[j] != op {
				t.Errorf("rule[%d] operations[%d] = %v, want %v", i, j, rule.Operations[j], op)
			}
		}
	}

	// Verify the three CEL variables.
	varByName := map[string]string{}
	for _, v := range policy.Spec.Variables {
		varByName[v.Name] = v.Expression
	}
	wantSA := fmt.Sprintf("system:serviceaccount:%s:%s", operatorNamespace, controllerSAName)
	if !strings.Contains(varByName["isController"], wantSA) {
		t.Errorf("isController expression %q does not contain the controller ServiceAccount %q", varByName["isController"], wantSA)
	}
	if _, ok := varByName["isClusterAdmin"]; !ok {
		t.Error("expected an isClusterAdmin variable")
	}
	if expr, ok := varByName["metadataOnlyUpdate"]; !ok {
		t.Error("expected a metadataOnlyUpdate variable")
	} else if !strings.Contains(expr, "object.spec == oldObject.spec") {
		t.Errorf("metadataOnlyUpdate expression %q must compare spec against oldObject.spec", expr)
	}

	// Verify validation expression.
	validation := policy.Spec.Validations[0]
	if want := "variables.isController || variables.isClusterAdmin || variables.metadataOnlyUpdate"; validation.Expression != want {
		t.Errorf("validation expression = %q, want %q", validation.Expression, want)
	}
	if validation.Reason == nil || *validation.Reason != metav1.StatusReasonForbidden {
		t.Error("expected validation reason Forbidden")
	}

	// The API server compiles the message expression as CEL: the double
	// quotes must survive Go-level concatenation.
	msg := validation.MessageExpression
	if !strings.HasPrefix(msg, `"`) || !strings.HasSuffix(msg, `"`) {
		t.Errorf("messageExpression must be a double-quoted CEL string literal, got %q", msg)
	}

	// Verify binding.
	if binding.Name != sandboxVAPName {
		t.Errorf("binding name = %q, want %q", binding.Name, sandboxVAPName)
	}
	if binding.Spec.PolicyName != sandboxVAPName {
		t.Errorf("binding policyName = %q, want %q", binding.Spec.PolicyName, sandboxVAPName)
	}
	wantActions := []admissionregv1.ValidationAction{admissionregv1.Deny, admissionregv1.Audit}
	if len(binding.Spec.ValidationActions) != len(wantActions) {
		t.Fatalf("validationActions = %v, want %v", binding.Spec.ValidationActions, wantActions)
	}
	for i, a := range wantActions {
		if binding.Spec.ValidationActions[i] != a {
			t.Errorf("validationActions[%d] = %v, want %v", i, binding.Spec.ValidationActions[i], a)
		}
	}
}

func TestEnsureSandboxVAPCreatesPolicyAndBinding(t *testing.T) {
	r, cl := newVAPTestReconciler(t, VAPSupportYes)

	if err := r.ensureSandboxVAP(context.Background()); err != nil {
		t.Fatalf("ensureSandboxVAP returned an error: %v", err)
	}

	policy := &admissionregv1.ValidatingAdmissionPolicy{}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: sandboxVAPName}, policy); err != nil {
		t.Fatalf("expected the policy to be created: %v", err)
	}
	binding := &admissionregv1.ValidatingAdmissionPolicyBinding{}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: sandboxVAPName}, binding); err != nil {
		t.Fatalf("expected the binding to be created: %v", err)
	}
}

func TestEnsureSandboxVAPCorrectsDrift(t *testing.T) {
	r, cl := newVAPTestReconciler(t, VAPSupportYes)
	ctx := context.Background()

	if err := r.ensureSandboxVAP(ctx); err != nil {
		t.Fatalf("initial ensure failed: %v", err)
	}

	// Simulate drift: rewrite the policy to allow all operations.
	policy := &admissionregv1.ValidatingAdmissionPolicy{}
	if err := cl.Get(ctx, types.NamespacedName{Name: sandboxVAPName}, policy); err != nil {
		t.Fatal(err)
	}
	policy.Spec.MatchConstraints.ResourceRules[0].Operations = []admissionregv1.OperationType{admissionregv1.Create}
	policy.Spec.Validations[0].Expression = "true"
	if err := cl.Update(ctx, policy); err != nil {
		t.Fatal(err)
	}

	// The next reconcile must restore the desired state.
	if err := r.ensureSandboxVAP(ctx); err != nil {
		t.Fatalf("drift-correcting ensure failed: %v", err)
	}

	policy = &admissionregv1.ValidatingAdmissionPolicy{}
	if err := cl.Get(ctx, types.NamespacedName{Name: sandboxVAPName}, policy); err != nil {
		t.Fatal(err)
	}
	if got := len(policy.Spec.MatchConstraints.ResourceRules[0].Operations); got != 2 {
		t.Errorf("expected the operations to be restored, got %d", got)
	}
	if policy.Spec.Validations[0].Expression == "true" {
		t.Error("expected the validation expression to be restored")
	}
}

func TestEnsureSandboxVAPSkipsOnUnsupportedOCP(t *testing.T) {
	r, cl := newVAPTestReconciler(t, VAPSupportNo)

	if err := r.ensureSandboxVAP(context.Background()); err != nil {
		t.Fatalf("ensureSandboxVAP returned an error on unsupported OCP: %v", err)
	}

	err := cl.Get(context.Background(), types.NamespacedName{Name: sandboxVAPName}, &admissionregv1.ValidatingAdmissionPolicy{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected no policy to be created, got err=%v", err)
	}
}

func TestEnsureSandboxVAPRemovesLeftoverOnUnsupportedOCP(t *testing.T) {
	ctx := context.Background()
	leftoverPolicy := &admissionregv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxVAPName},
	}
	leftoverBinding := &admissionregv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxVAPName},
	}

	r, cl := newVAPTestReconciler(t, VAPSupportNo, leftoverPolicy, leftoverBinding)

	if err := r.ensureSandboxVAP(ctx); err != nil {
		t.Fatalf("ensureSandboxVAP returned an error while removing a leftover policy: %v", err)
	}

	err := cl.Get(ctx, types.NamespacedName{Name: sandboxVAPName}, &admissionregv1.ValidatingAdmissionPolicy{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected the leftover policy to be removed, got err=%v", err)
	}
	err = cl.Get(ctx, types.NamespacedName{Name: sandboxVAPName}, &admissionregv1.ValidatingAdmissionPolicyBinding{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected the leftover binding to be removed, got err=%v", err)
	}
}

func TestEnsureSandboxVAPRedetectsUnknownVersion(t *testing.T) {
	r, cl := newVAPTestReconciler(t, VAPSupportUnknown, testClusterVersion(t, "4.22.2"))

	if err := r.ensureSandboxVAP(context.Background()); err != nil {
		t.Fatalf("ensureSandboxVAP returned an error on unknown version with a readable ClusterVersion: %v", err)
	}
	if r.VAPSupport != VAPSupportYes {
		t.Errorf("expected VAPSupport to resolve to VAPSupportYes, got %v", r.VAPSupport)
	}

	policy := &admissionregv1.ValidatingAdmissionPolicy{}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: sandboxVAPName}, policy); err != nil {
		t.Fatalf("expected the policy to be created after re-detection: %v", err)
	}
}

func TestEnsureSandboxVAPSilentNoOpOnNonOCP(t *testing.T) {
	// On non-OCP clusters the ClusterVersion CR does not exist. The function
	// must return nil (no-op) instead of an error, so the controller starts
	// normally.
	r, cl := newVAPTestReconciler(t, VAPSupportUnknown)
	// No ClusterVersion object in the fake client, but the scheme is registered
	// so the error is NotFound rather than NoMatchError.

	if err := r.ensureSandboxVAP(context.Background()); err != nil {
		t.Fatalf("expected a no-op on non-OCP, got error: %v", err)
	}
	if r.VAPSupport != VAPSupportNo {
		t.Errorf("expected VAPSupport to resolve to VAPSupportNo on non-OCP, got %v", r.VAPSupport)
	}

	err := cl.Get(context.Background(), types.NamespacedName{Name: sandboxVAPName}, &admissionregv1.ValidatingAdmissionPolicy{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected no policy to be created on non-OCP, got err=%v", err)
	}
}

func TestCleanupSandboxVAPOnShutdown(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := admissionregv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	existingPolicy := &admissionregv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxVAPName},
	}
	existingBinding := &admissionregv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxVAPName},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingPolicy, existingBinding).Build()

	if err := CleanupSandboxVAPOnShutdown(ctx, cl); err != nil {
		t.Fatalf("CleanupSandboxVAPOnShutdown returned an error: %v", err)
	}

	err := cl.Get(ctx, types.NamespacedName{Name: sandboxVAPName}, &admissionregv1.ValidatingAdmissionPolicy{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected the policy to be removed, got err=%v", err)
	}
	err = cl.Get(ctx, types.NamespacedName{Name: sandboxVAPName}, &admissionregv1.ValidatingAdmissionPolicyBinding{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected the binding to be removed, got err=%v", err)
	}
}
