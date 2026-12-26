// SPDX-FileCopyrightText: 2026 SAP SE or an SAP affiliate company and Greenhouse contributors
// SPDX-License-Identifier: Apache-2.0

// Package controller contains the single controller that reconciles ApplicationSpecificRole.
package controller

import (
	"context"
	"errors"
	"maps"
	"slices"

	greenhousev1alpha1 "github.com/cloudoperators/greenhouse/api/v1alpha1"
	repoguardv1 "github.com/cloudoperators/repo-guard/api/v1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	pmapis "github.com/cloudoperators/permission-manager/api"
	pmmeta "github.com/cloudoperators/permission-manager/api/meta"
	"github.com/cloudoperators/permission-manager/api/v1alpha1"
	"github.com/cloudoperators/permission-manager/internal/audit"
	pmccrn "github.com/cloudoperators/permission-manager/internal/ccrn"
	pmconfig "github.com/cloudoperators/permission-manager/internal/config"
	"github.com/cloudoperators/permission-manager/internal/lifecycle"
	"github.com/cloudoperators/permission-manager/internal/provider/github"
	pmk8s "github.com/cloudoperators/permission-manager/internal/provider/k8s"
	pmutils "github.com/cloudoperators/permission-manager/internal/utils"
)

// ASRReconciler is the single controller for ApplicationSpecificRole.
type ASRReconciler struct {
	client.Client
	Cfg                     *pmconfig.ProviderConfig
	PodNamespace            string
	ProviderConfigName      string
	Log                     logr.Logger
	AuditLog                *audit.Logger
	K8sCCRNParser           *pmccrn.Parser
	MaxConcurrentReconciles int

	k8sClusterStore toolscache.Store
	// wiredProviders records which providers had their watches registered in SetupWithManager.
	wiredProviders map[pmmeta.ProviderType]bool
	ghPhase        *github.Phase
	recorder       events.EventRecorder
}

// +kubebuilder:rbac:groups=permission-manager.cloudoperators.dev,resources=applicationspecificroles,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=permission-manager.cloudoperators.dev,resources=applicationspecificroles/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=permission-manager.cloudoperators.dev,resources=applicationspecificroles/finalizers,verbs=update
// +kubebuilder:rbac:groups=permission-manager.cloudoperators.dev,resources=connectorbindings,verbs=get;list;watch
// +kubebuilder:rbac:groups=permission-manager.cloudoperators.dev,resources=functionalroles,verbs=get;list;watch
// +kubebuilder:rbac:groups=permission-manager.cloudoperators.dev,resources=serviceidentities,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups="events.k8s.io",resources=events,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=greenhouse.sap,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=serviceaccounts/token,verbs=create
// +kubebuilder:rbac:groups=repo-guard.cloudoperators.dev,resources=githubteams;githubteamrepositories;githuborganizations,verbs=get;list;watch;create;update;patch;delete

// SetupWithManager registers the controller with the manager.
func (r *ASRReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.recorder = mgr.GetEventRecorder("asr-controller")

	r.ghPhase = github.New(r.Client, r.AuditLog, r.Log)
	r.ghPhase.APIReader = mgr.GetAPIReader()

	b := ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.ApplicationSpecificRole{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.reconcileAllASRs),
			builder.WithPredicates(lifecycle.ProviderConfigPredicate(r.ProviderConfigName, r.PodNamespace)),
		).
		Watches(
			&v1alpha1.ConnectorBinding{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueASRsForConnectorBinding),
		).
		Watches(
			// Re-enqueue the ASRs a ServiceIdentity references so they recompute subjects.
			// Fires on Create/Delete and on spec.roles/spec.name change, not status churn.
			&v1alpha1.ServiceIdentity{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueASRsForServiceIdentity),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc:  func(event.CreateEvent) bool { return true },
				UpdateFunc:  serviceIdentityTriggersReconcile,
				DeleteFunc:  func(event.DeleteEvent) bool { return true },
				GenericFunc: func(event.GenericEvent) bool { return false },
			}),
		)

	// Provider watches are registered only for providers enabled at startup: watching a
	// kind whose CRD is not installed (e.g. repo-guard or Greenhouse absent) keeps the
	// source from syncing and the controller never starts.
	r.wiredProviders = map[pmmeta.ProviderType]bool{}

	if r.Cfg.Enabled(string(pmmeta.ProviderGithub)) {
		b = b.
			Watches(
				&repoguardv1.GithubTeam{},
				handler.EnqueueRequestsFromMapFunc(r.enqueueASRForGithubTeam),
			).
			Watches(
				// Recover missing-org ASRs when the CR appears, and refresh ASRs that target an
				// org whose labels/identity change (PM copies org labels & LDAP onto team CRs, so
				// those must track org edits). Update fires only on label/spec.organization changes,
				// never on repo-guard's status-only churn.
				&repoguardv1.GithubOrganization{},
				handler.EnqueueRequestsFromMapFunc(r.enqueueASRsForGithubOrganization),
				builder.WithPredicates(predicate.Funcs{
					CreateFunc:  func(event.CreateEvent) bool { return true },
					UpdateFunc:  githubOrgTriggersReconcile,
					DeleteFunc:  func(event.DeleteEvent) bool { return false },
					GenericFunc: func(event.GenericEvent) bool { return false },
				}),
			)
		r.wiredProviders[pmmeta.ProviderGithub] = true
	}

	if r.Cfg.Enabled(string(pmmeta.ProviderKubernetes)) {
		clusterInformer, err := mgr.GetCache().GetInformer(context.Background(), &greenhousev1alpha1.Cluster{})
		if err != nil {
			return err
		}
		sharedInformer, ok := clusterInformer.(toolscache.SharedIndexInformer)
		if !ok {
			return errors.New("cluster informer does not implement SharedIndexInformer")
		}
		r.k8sClusterStore = sharedInformer.GetStore()
		b = b.Watches(
			&greenhousev1alpha1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueASRsForCluster),
		)
		r.wiredProviders[pmmeta.ProviderKubernetes] = true
	}

	return b.Complete(r)
}

// providerActive reports whether a provider is enabled in the current config and had its
// watches wired at startup. A provider enabled only via a later config reload stays
// inactive until the manager restarts, since its watches/informers do not exist.
func (r *ASRReconciler) providerActive(p pmmeta.ProviderType) bool {
	return r.wiredProviders[p] && r.Cfg.Enabled(string(p))
}

// Reconcile loads the ASR and routes to EnsureCreated or EnsureDeleted via the lifecycle engine.
func (r *ASRReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return lifecycle.Reconcile(ctx, r.Client, req.NamespacedName, &v1alpha1.ApplicationSpecificRole{}, r, nil)
}

// EnsureCreated reconciles the ASR towards its desired state.
func (r *ASRReconciler) EnsureCreated(ctx context.Context, obj lifecycle.RuntimeObject) (ctrl.Result, lifecycle.ReconcileResult, error) {
	asr := obj.(*v1alpha1.ApplicationSpecificRole)

	if r.providerActive(pmmeta.ProviderGithub) {
		var errs []error
		var problems github.GithubConfigProblems
		var desiredOrgs []client.ObjectKey
		prunable := true
		for _, ref := range asr.Spec.ConnectorRefs {
			cb := &v1alpha1.ConnectorBinding{}
			if err := r.Get(ctx, types.NamespacedName{Name: ref, Namespace: asr.Namespace}, cb); err != nil {
				prunable = false // unloaded binding may still contribute orgs
				continue
			}
			if cb.Spec.Provider == string(pmmeta.ProviderGithub) {
				desired, probs, err := r.ghPhase.Reconcile(ctx, asr, cb)
				if err != nil {
					errs = append(errs, err)
				}
				problems.Merge(probs)
				desiredOrgs = append(desiredOrgs, desired...)
			}
		}
		// Prune once from the aggregate: field manager is per-ASR, so per-binding prune
		// would release another binding's entries.
		if prunable {
			if err := r.ghPhase.PruneStaleOrgs(ctx, asr, desiredOrgs); err != nil {
				errs = append(errs, err)
			}
		}
		// Set once from the aggregate so a healthy binding can't clear another's signal.
		github.SetGithubConfigValidity(asr, problems)
		if len(errs) > 0 {
			return ctrl.Result{}, lifecycle.Failed, errors.Join(errs...)
		}
	}

	if r.providerActive(pmmeta.ProviderKubernetes) {
		return r.reconcileKubernetes(ctx, asr)
	}

	return ctrl.Result{}, lifecycle.Success, nil
}

// EnsureDeleted cleans up resources owned by the ASR.
func (r *ASRReconciler) EnsureDeleted(ctx context.Context, obj lifecycle.RuntimeObject) (ctrl.Result, lifecycle.ReconcileResult, error) {
	asr := obj.(*v1alpha1.ApplicationSpecificRole)

	if r.providerActive(pmmeta.ProviderGithub) {
		var errs []error
		for _, ref := range asr.Spec.ConnectorRefs {
			cb := &v1alpha1.ConnectorBinding{}
			if err := r.Get(ctx, types.NamespacedName{Name: ref, Namespace: asr.Namespace}, cb); err != nil {
				continue
			}
			if cb.Spec.Provider == string(pmmeta.ProviderGithub) {
				if err := r.ghPhase.ReconcileDelete(ctx, asr); err != nil {
					errs = append(errs, err)
				}
			}
		}
		if len(errs) > 0 {
			return ctrl.Result{}, lifecycle.Failed, errors.Join(errs...)
		}
	}

	if r.providerActive(pmmeta.ProviderKubernetes) {
		return r.cleanUpKubernetes(ctx, asr)
	}

	return ctrl.Result{}, lifecycle.Success, nil
}

// defaultRemoteClientFactory adapts pmutils.NewRemoteClient's variadic
// signature to the non-variadic pmk8s.RemoteClientFactory.
func defaultRemoteClientFactory(ctx context.Context, c client.Client, clusterName, namespace string) (client.Client, error) {
	return pmutils.NewRemoteClient(ctx, c, clusterName, namespace)
}

// reconcileKubernetes constructs a fresh k8s Phase and runs the create/update
// subroutine chain. The Phase fetches its own ConnectorBindings via
// EnsureConnectorBindings — the controller passes nothing beyond the ASR.
func (r *ASRReconciler) reconcileKubernetes(ctx context.Context, asr *v1alpha1.ApplicationSpecificRole) (ctrl.Result, lifecycle.ReconcileResult, error) {
	p := &pmk8s.Phase{
		Client:       r.Client,
		RemoteClient: defaultRemoteClientFactory,
		AuditLog:     r.AuditLog,
		Log:          r.Log,
		ClusterStore: r.k8sClusterStore,
		CCRNParser:   r.K8sCCRNParser,
	}
	routines := []lifecycle.SubRoutine{
		p.EnsureASRValidity(asr),
		p.EnsureConnectorBindings(asr),
		p.EnsureSubjects(asr),
		p.EnsureSharedClusterRoles(asr),
		p.EnsureRbacCompiled(asr),
		p.EnsureOrphansCleanedUp(asr),
		p.EnsureRbacApplied(asr),
		p.EnsureSubjectsReconciled(asr),
		p.EnsureSharedClusterRoleOrphansRemoved(asr),
		p.EnsureLegacyRBACRemoved(asr),
		p.EnsureProviderStatus(asr),
	}
	return lifecycle.ExecuteSubRoutine(ctx, routines)
}

// cleanUpKubernetes constructs a fresh k8s Phase and runs the delete-path
// subroutine chain. Operates off status alone — no CBs needed.
func (r *ASRReconciler) cleanUpKubernetes(ctx context.Context, asr *v1alpha1.ApplicationSpecificRole) (ctrl.Result, lifecycle.ReconcileResult, error) {
	p := &pmk8s.Phase{
		Client:       r.Client,
		RemoteClient: defaultRemoteClientFactory,
		AuditLog:     r.AuditLog,
		Log:          r.Log,
		ClusterStore: r.k8sClusterStore,
		CCRNParser:   r.K8sCCRNParser,
	}
	routines := []lifecycle.SubRoutine{
		p.EnsureRbacRemoved(asr),
	}
	return lifecycle.ExecuteSubRoutine(ctx, routines)
}

// GetEventRecorder returns the event recorder.
func (r *ASRReconciler) GetEventRecorder() events.EventRecorder {
	return r.recorder
}

// enqueueASRsForServiceIdentity enqueues the ASRs a ServiceIdentity references so they
// recompute their binding subjects. Uses the object's own spec.roles (present even on delete).
func (r *ASRReconciler) enqueueASRsForServiceIdentity(_ context.Context, obj client.Object) []ctrl.Request {
	si, ok := obj.(*v1alpha1.ServiceIdentity)
	if !ok {
		return nil
	}
	requests := make([]ctrl.Request, 0, len(si.Spec.Roles))
	for _, role := range si.Spec.Roles {
		requests = append(requests, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: role, Namespace: si.Namespace},
		})
	}
	return requests
}

// serviceIdentityTriggersReconcile fires when a change affects derived subjects: the referenced
// roles, the username, the connector set, or the identity entering deletion. Status-only churn is
// ignored.
func serviceIdentityTriggersReconcile(e event.UpdateEvent) bool {
	oldSI, ok1 := e.ObjectOld.(*v1alpha1.ServiceIdentity)
	newSI, ok2 := e.ObjectNew.(*v1alpha1.ServiceIdentity)
	if !ok1 || !ok2 {
		return false
	}
	if oldSI.DeletionTimestamp.IsZero() != newSI.DeletionTimestamp.IsZero() {
		return true
	}
	return oldSI.Spec.Name != newSI.Spec.Name ||
		!slices.Equal(oldSI.Spec.Roles, newSI.Spec.Roles) ||
		!slices.Equal(oldSI.Spec.ConnectorRefs, newSI.Spec.ConnectorRefs)
}

// reconcileAllASRs reloads pm-provider-cm and enqueues all ASRs.
func (r *ASRReconciler) reconcileAllASRs(ctx context.Context, _ client.Object) []ctrl.Request {
	newCfg, err := pmconfig.ReloadProviderConfig(ctx, r.Client, r.ProviderConfigName, r.PodNamespace)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to reload provider config")
		return nil
	}
	r.Cfg = newCfg
	for _, p := range []pmmeta.ProviderType{pmmeta.ProviderGithub, pmmeta.ProviderKubernetes} {
		if newCfg.Enabled(string(p)) && !r.wiredProviders[p] {
			ctrl.LoggerFrom(ctx).Info("provider enabled in config but not wired at startup, restart required to activate it", "provider", p)
		}
	}

	var list v1alpha1.ApplicationSpecificRoleList
	if err := r.List(ctx, &list); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list ASRs")
		return nil
	}
	requests := make([]ctrl.Request, 0, len(list.Items))
	for _, asr := range list.Items {
		if !asr.DeletionTimestamp.IsZero() {
			continue
		}
		requests = append(requests, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: asr.Name, Namespace: asr.Namespace},
		})
	}
	return requests
}

// enqueueASRsForConnectorBinding enqueues all ASRs that reference the changed ConnectorBinding.
func (r *ASRReconciler) enqueueASRsForConnectorBinding(ctx context.Context, obj client.Object) []ctrl.Request {
	var list v1alpha1.ApplicationSpecificRoleList
	if err := r.List(ctx, &list, client.MatchingFields{pmapis.ASRConnectorRefsField: obj.GetName()}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list ASRs for ConnectorBinding", "name", obj.GetName())
		return nil
	}
	requests := make([]ctrl.Request, 0, len(list.Items))
	for _, asr := range list.Items {
		requests = append(requests, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: asr.Name, Namespace: asr.Namespace},
		})
	}
	return requests
}

// enqueueASRForGithubTeam enqueues the ASR that owns the changed GithubTeam via labels.
func (r *ASRReconciler) enqueueASRForGithubTeam(_ context.Context, obj client.Object) []ctrl.Request {
	labels := obj.GetLabels()
	if labels == nil {
		return nil
	}
	asrName := labels[pmapis.LabelSourceASR]
	asrNamespace := labels[pmapis.LabelSourceNamespace]
	if asrName == "" || asrNamespace == "" {
		return nil
	}
	return []ctrl.Request{
		{NamespacedName: types.NamespacedName{Name: asrName, Namespace: asrNamespace}},
	}
}

// enqueueASRsForCluster enqueues all ASRs when a Cluster changes.
func (r *ASRReconciler) enqueueASRsForCluster(ctx context.Context, _ client.Object) []ctrl.Request {
	return r.enqueueAllActiveASRs(ctx, "cluster")
}

// githubOrgTriggersReconcile reports whether a GithubOrganization Update event should
// re-enqueue dependent ASRs: only a label or spec.organization change (the fields PM reads
// and copies onto team CRs), never repo-guard's status-only churn.
func githubOrgTriggersReconcile(e event.UpdateEvent) bool {
	oldOrg, ok1 := e.ObjectOld.(*repoguardv1.GithubOrganization)
	newOrg, ok2 := e.ObjectNew.(*repoguardv1.GithubOrganization)
	if !ok1 || !ok2 {
		return false
	}
	return !maps.Equal(oldOrg.Labels, newOrg.Labels) ||
		oldOrg.Spec.Organization != newOrg.Spec.Organization
}

// enqueueASRsForGithubOrganization enqueues the ASRs affected by an org CR event: those
// blocked on this org being missing (recovery), plus those whose github target is this org
// (so org label/LDAP edits refresh their team CRs). Other ASRs are skipped so an org event
// doesn't re-reconcile everything.
func (r *ASRReconciler) enqueueASRsForGithubOrganization(ctx context.Context, obj client.Object) []ctrl.Request {
	var list v1alpha1.ApplicationSpecificRoleList
	if err := r.List(ctx, &list); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list ASRs", "trigger", "githuborganization")
		return nil
	}

	// The changed org's target id, to match ASRs that provision into it. Empty when the CR
	// lacks the instance label / spec.organization (e.g. a create before Helm fills them in);
	// then only the missing-org recovery arm applies.
	var changedTargetID string
	if org, ok := obj.(*repoguardv1.GithubOrganization); ok {
		changedTargetID = github.OrgTargetID(org)
	}

	requests := make([]ctrl.Request, 0)
	for i := range list.Items {
		asr := &list.Items[i]
		if !asr.DeletionTimestamp.IsZero() {
			continue
		}
		if asrBlockedOnMissingOrg(asr) || asrTargetsGithubOrg(asr, changedTargetID) {
			requests = append(requests, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: asr.Name, Namespace: asr.Namespace},
			})
		}
	}
	return requests
}

// asrBlockedOnMissingOrg reports whether the ASR is held in InvalidConfig for a missing
// GithubOrganization, so a new/updated org CR can release it.
func asrBlockedOnMissingOrg(asr *v1alpha1.ApplicationSpecificRole) bool {
	c := pmmeta.GetConditionByType(asr.Status.Conditions, pmmeta.InvalidConfigCondition)
	return c != nil && c.Status == metav1.ConditionTrue &&
		c.Reason == string(pmmeta.MissingGithubOrganizationReason)
}

// asrTargetsGithubOrg reports whether the ASR has a github provider target with the given id.
// An empty targetID never matches.
func asrTargetsGithubOrg(asr *v1alpha1.ApplicationSpecificRole, targetID string) bool {
	if targetID == "" {
		return false
	}
	ps := pmmeta.GetProviderStatus(asr.Status.Providers, pmmeta.ProviderGithub)
	if ps == nil {
		return false
	}
	for _, t := range ps.Targets {
		if t.TargetID == targetID {
			return true
		}
	}
	return false
}

// enqueueAllActiveASRs returns requests for all non-deleting ASRs. trigger labels
// the source in logs so the two watch arms are distinguishable.
func (r *ASRReconciler) enqueueAllActiveASRs(ctx context.Context, trigger string) []ctrl.Request {
	var list v1alpha1.ApplicationSpecificRoleList
	if err := r.List(ctx, &list); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "failed to list ASRs", "trigger", trigger)
		return nil
	}
	requests := make([]ctrl.Request, 0, len(list.Items))
	for _, asr := range list.Items {
		if !asr.DeletionTimestamp.IsZero() {
			continue
		}
		requests = append(requests, ctrl.Request{
			NamespacedName: types.NamespacedName{Name: asr.Name, Namespace: asr.Namespace},
		})
	}
	return requests
}
