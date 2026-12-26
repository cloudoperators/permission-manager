// SPDX-FileCopyrightText: 2026 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	pmmeta "github.com/cloudoperators/permission-manager/api/meta"
	"github.com/cloudoperators/permission-manager/api/v1alpha1"
	pmconfig "github.com/cloudoperators/permission-manager/internal/config"
	"github.com/cloudoperators/permission-manager/internal/lifecycle"
)

const testProviderCM = "pm-provider-cm"

func providerCfg(t *testing.T, data map[string]string) *pmconfig.ProviderConfig {
	t.Helper()
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: testProviderCM, Namespace: "default"},
		Data:       data,
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(cm).Build()
	cfg, err := pmconfig.NewProviderConfig(t.Context(), c, testProviderCM, "default")
	if err != nil {
		t.Fatalf("load provider config: %v", err)
	}
	return cfg
}

func TestProviderActive(t *testing.T) {
	tests := []struct {
		name    string
		data    map[string]string
		wired   bool
		wantAct bool
	}{
		{name: "enabled and wired", data: map[string]string{"github": "true"}, wired: true, wantAct: true},
		{name: "absent key (fail-open) and wired", data: nil, wired: true, wantAct: true},
		{name: "disabled but wired (runtime disable)", data: map[string]string{"github": "false"}, wired: true, wantAct: false},
		{name: "enabled but not wired (runtime enable)", data: map[string]string{"github": "true"}, wired: false, wantAct: false},
		{name: "disabled and not wired", data: map[string]string{"github": "false"}, wired: false, wantAct: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &ASRReconciler{
				Cfg:            providerCfg(t, tt.data),
				wiredProviders: map[pmmeta.ProviderType]bool{pmmeta.ProviderGithub: tt.wired},
			}
			if got := r.providerActive(pmmeta.ProviderGithub); got != tt.wantAct {
				t.Errorf("providerActive(github) = %v, want %v", got, tt.wantAct)
			}
		})
	}
}

// TestEnsureCreated_SkipsUnwiredProviders: when providers were not wired at startup (their
// CRDs may be absent), reconcile must not touch them even if the config later enables them.
// ghPhase and k8sClusterStore are nil here, so reaching either provider would panic.
func TestEnsureCreated_SkipsUnwiredProviders(t *testing.T) {
	asr := &v1alpha1.ApplicationSpecificRole{
		ObjectMeta: metav1.ObjectMeta{Name: "asr", Namespace: "default"},
		Spec:       v1alpha1.ApplicationSpecificRoleSpec{ConnectorRefs: []string{"gh"}},
	}
	cb := &v1alpha1.ConnectorBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "gh", Namespace: "default"},
		Spec:       v1alpha1.ConnectorBindingSpec{Name: "gh", Provider: string(pmmeta.ProviderGithub)},
	}
	s := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(s) // repo-guard types deliberately not registered
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(asr, cb).Build()

	r := &ASRReconciler{
		Client:         c,
		Cfg:            providerCfg(t, map[string]string{"github": "true", "kubernetes": "true"}),
		wiredProviders: map[pmmeta.ProviderType]bool{},
	}

	_, res, err := r.EnsureCreated(t.Context(), asr)
	if err != nil {
		t.Fatalf("EnsureCreated returned error: %v", err)
	}
	if res != lifecycle.Success {
		t.Errorf("EnsureCreated result = %q, want %q", res, lifecycle.Success)
	}
}
