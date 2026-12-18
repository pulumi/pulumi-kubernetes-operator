// Copyright 2016-2025, Pulumi Corporation.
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

package pulumi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/operator-framework/operator-lib/handler"
	"github.com/pulumi/pulumi-kubernetes-operator/v2/agent/pkg/gitauth"
	autov1alpha1 "github.com/pulumi/pulumi-kubernetes-operator/v2/operator/api/auto/v1alpha1"
	"github.com/pulumi/pulumi-kubernetes-operator/v2/operator/api/pulumi/shared"
	pulumiv1 "github.com/pulumi/pulumi-kubernetes-operator/v2/operator/api/pulumi/v1"
	updateapply "github.com/pulumi/pulumi-kubernetes-operator/v2/operator/internal/apply/auto/v1alpha1"
	stackapply "github.com/pulumi/pulumi-kubernetes-operator/v2/operator/internal/apply/pulumi/v1"
	auto "github.com/pulumi/pulumi-kubernetes-operator/v2/operator/internal/controller/auto"
	"github.com/pulumi/pulumi-kubernetes-operator/v2/operator/pkg/pathfilter"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	metav1apply "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	ctrlhandler "sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

var (
	errRequirementNotRun = fmt.Errorf("prerequisite has not run to completion")
	errRequirementFailed = fmt.Errorf("prerequisite failed")
)

type errRequirementOutOfDate struct {
	LastUpdateName string
	TimeElapsed    time.Duration
}

func (e errRequirementOutOfDate) Error() string {
	return "prerequisite is out of date"
}

const (
	programRefIndexFieldName     = ".spec.programRef.name"      // this is an arbitrary string, named for the field it indexes
	fluxSourceIndexFieldName     = ".spec.fluxSource.sourceRef" // an arbitrary name, named for the field it indexes
	ttlForCompletedUpdate        = time.Hour * 24
	sourceUnavailableRequeueWait = 30 * time.Second // safety-net requeue in case a watch event is missed
	updateCacheLagRequeue        = 5 * time.Second  // the current Update exists but hasn't reached our cache yet
	updateInFlightRequeue        = 5 * time.Minute  // safety-net poll while an update is running
)

const (
	FieldManager               = "pulumi-kubernetes-operator"
	StackFinalizerFieldManager = "pulumi-kubernetes-operator/stack-finalizer"
	StackStatusFieldManager    = "pulumi-kubernetes-operator/stack-status"
	PrerequisiteFieldManager   = "pulumi-kubernetes-operator/prerequisite-request"
	PulumiFinalizer            = "finalizer.stack.pulumi.com"
)

// prerequisiteIndexFieldName is the name used for indexing the prerequisites field.
const prerequisiteIndexFieldName = "spec.prerequisites.name"

const stackControllerName = "stack-controller"

// SetupWithManager sets up the controller with the Manager.
func (r *StackReconciler) SetupWithManager(mgr ctrl.Manager) error {
	var err error
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	blder := ctrl.NewControllerManagedBy(mgr).Named(stackControllerName)
	opts := controller.Options{}

	// Filter for update events where an object's metadata.generation is changed (no spec change!),
	// or the "force reconcile" annotation is used (and not marked as handled).
	predicates := []predicate.Predicate{
		predicate.Or(
			predicate.And(predicate.GenerationChangedPredicate{}, predicate.Not(&finalizerAddedPredicate{})),
			ReconcileRequestedPredicate{}),
	}

	// Track metrics about stacks.
	stackInformer, err := mgr.GetCache().GetInformer(context.Background(), &pulumiv1.Stack{})
	if err != nil {
		return err
	}
	if _, err = stackInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    newStackCallback,
		UpdateFunc: updateStackCallback,
		DeleteFunc: deleteStackCallback,
	}); err != nil {
		return err
	}

	// Maintain an index of stacks->dependents; so that when a stack succeeds, we can requeue any
	// stacks that might be waiting for it.
	indexer := mgr.GetFieldIndexer()
	if err = indexer.IndexField(context.Background(), &pulumiv1.Stack{}, prerequisiteIndexFieldName, func(o client.Object) []string {
		stack := o.(*pulumiv1.Stack)
		names := make([]string, len(stack.Spec.Prerequisites))
		for i := range stack.Spec.Prerequisites {
			names[i] = stack.Spec.Prerequisites[i].Name
		}
		return names
	}); err != nil {
		return err
	}

	enqueueDependents := func(ctx context.Context, stack client.Object) []reconcile.Request {
		var dependentStacks pulumiv1.StackList
		err := mgr.GetClient().List(ctx, &dependentStacks,
			client.InNamespace(stack.GetNamespace()),
			client.MatchingFields{prerequisiteIndexFieldName: stack.GetName()})
		if err == nil {
			reqs := make([]reconcile.Request, len(dependentStacks.Items))
			for i := range dependentStacks.Items {
				reqs[i].NamespacedName = client.ObjectKeyFromObject(&dependentStacks.Items[i])
			}
			return reqs
		}
		// we don't get to return an error; only to fail quietly
		mgr.GetLogger().Error(err, "failed to fetch dependents for object", "name", stack.GetName(), "namespace", stack.GetNamespace())
		return nil
	}

	// Watch for changes to primary resource Stack
	blder = blder.Watches(&pulumiv1.Stack{}, &handler.InstrumentedEnqueueRequestForObject[client.Object]{}, builder.WithPredicates(predicates...))

	// Watch stacks so that dependent stacks can be requeued when they change
	blder = blder.Watches(&pulumiv1.Stack{}, ctrlhandler.EnqueueRequestsFromMapFunc(enqueueDependents),
		builder.WithPredicates(&stackReadyPredicate{}, &auto.DebugPredicate{Controller: stackControllerName}))

	// Watch Programs, and look up which (if any) Stack refers to them when they change

	// Index stacks against the names of programs they reference
	if err = indexer.IndexField(context.Background(), &pulumiv1.Stack{}, programRefIndexFieldName, func(o client.Object) []string {
		stack := o.(*pulumiv1.Stack)
		if stack.Spec.ProgramRef != nil {
			return []string{stack.Spec.ProgramRef.Name}
		}
		return nil
	}); err != nil {
		return err
	}

	// this encodes the "use an index to look up the stacks used by a source" pattern which both
	// ProgramRef and FluxSource need.
	enqueueStacksForSourceFunc := func(indexName string, getFieldKey func(client.Object) string) func(context.Context, client.Object) []reconcile.Request {
		return func(ctx context.Context, src client.Object) []reconcile.Request {
			var stacks pulumiv1.StackList
			err := mgr.GetClient().List(ctx, &stacks,
				client.InNamespace(src.GetNamespace()),
				client.MatchingFields{indexName: getFieldKey(src)})
			if err == nil {
				reqs := make([]reconcile.Request, len(stacks.Items))
				for i := range stacks.Items {
					reqs[i].NamespacedName = client.ObjectKeyFromObject(&stacks.Items[i])
				}
				return reqs
			}
			// we don't get to return an error; only to fail quietly
			mgr.GetLogger().Error(err, "failed to fetch stack referring to source",
				"gvk", src.GetObjectKind().GroupVersionKind(),
				"name", src.GetName(),
				"namespace", src.GetNamespace())
			return nil
		}
	}
	var program unstructured.Unstructured
	program.SetAPIVersion(pulumiv1.GroupVersion.String())
	program.SetKind("Program")
	blder = blder.Watches(&program, ctrlhandler.EnqueueRequestsFromMapFunc(
		enqueueStacksForSourceFunc(programRefIndexFieldName,
			func(obj client.Object) string {
				return obj.GetName()
			})),
		builder.WithPredicates(&SourceRevisionChangePredicate{}, &auto.DebugPredicate{Controller: stackControllerName}))

	// Watch the stack's workspace and update objects
	blder = blder.Watches(&autov1alpha1.Workspace{},
		ctrlhandler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &pulumiv1.Stack{}),
		builder.WithPredicates(&workspaceReadyPredicate{}, &auto.DebugPredicate{Controller: stackControllerName}))
	blder = blder.Watches(&autov1alpha1.Update{},
		ctrlhandler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &pulumiv1.Stack{}),
		builder.WithPredicates(&updateCompletePredicate{}, &auto.DebugPredicate{Controller: stackControllerName}))

	c, err := blder.WithOptions(opts).Build(r)
	if err != nil {
		return err
	}

	// Lazily watch Flux sources we get told about, and look up the Stack(s) using them when they change

	// Index the stacks against the type and name of sources they reference.
	if err = indexer.IndexField(context.Background(), &pulumiv1.Stack{}, fluxSourceIndexFieldName, func(o client.Object) []string {
		stack := o.(*pulumiv1.Stack)
		if source := stack.Spec.FluxSource; source != nil {
			gvk, err := getSourceGVK(source.SourceRef)
			if err != nil {
				mgr.GetLogger().Error(err, "unable to parse .sourceRef.apiVersion in Flux source")
				return nil
			}
			// the keys include the type, because the references are not of a fixed type of object
			return []string{fluxSourceKey(gvk, source.SourceRef.Name)}
		}
		return nil
	}); err != nil {
		return err
	}

	// We can't watch a specific type (i.e., using source.Kind) here; what we have to do is wait
	// until we see stacks that refer to particular kinds, then watch those. Technically this can
	// "leak" watches -- we may end up watching kinds that are no longer mentioned in stacks. My
	// assumption is that the number of distinct types that might be mentioned (including typos) is
	// low enough that this remains acceptably cheap.

	// Keep track of types we've already watched, so we don't install more than one handler for a
	// type.
	watched := make(map[schema.GroupVersionKind]struct{})
	watchedMu := sync.Mutex{}

	// Calling this will attempt to install a watch for the kind given in the source reference. It
	// will return an error if there's something wrong with the source reference or if the watch
	// could not be attempted otherwise. If the kind cannot be found then this will keep trying in
	// the background until the context given to controller.Start is cancelled, rather than return
	// an error.
	r.maybeWatchFluxSourceKind = func(src shared.FluxSourceReference) error {
		gvk, err := getSourceGVK(src)
		if err != nil {
			return err
		}
		watchedMu.Lock()
		_, ok := watched[gvk]
		if !ok {
			watched[gvk] = struct{}{}
		}
		watchedMu.Unlock()
		if !ok {
			var sourceKind unstructured.Unstructured
			sourceKind.SetGroupVersionKind(gvk)
			mgr.GetLogger().Info("installing watcher for newly seen source kind", "GroupVersionKind", gvk)
			err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &sourceKind,
				ctrlhandler.TypedEnqueueRequestsFromMapFunc(
					enqueueStacksForSourceFunc(fluxSourceIndexFieldName, func(obj client.Object) string {
						gvk := obj.GetObjectKind().GroupVersionKind()
						return fluxSourceKey(gvk, obj.GetName())
					})), &SourceRevisionChangePredicate{}, &auto.DebugPredicate{Controller: stackControllerName}))
			if err != nil {
				watchedMu.Lock()
				delete(watched, gvk)
				watchedMu.Unlock()
				mgr.GetLogger().Error(err, "failed to watch source kind", "GroupVersionKind", gvk)
				return err
			}
		}
		return nil
	}

	return nil
}

// isRequirementSatisfied checks the given readiness requirement against the given stack, and
// returns nil if the requirement is satisfied, and an error otherwise. The requirement can be nil
// itself, in which case the prerequisite is only that the stack succeeded on its last run.
func isRequirementSatisfied(req *shared.RequirementSpec, stack *pulumiv1.Stack) error {
	syncRequest, _ := getReconcileRequestAnnotation(stack)
	if stack.Status.LastUpdate == nil ||
		stack.Status.LastUpdate.Generation != stack.GetGeneration() ||
		stack.Status.LastUpdate.ReconcileRequest != syncRequest {
		return errRequirementNotRun
	}
	if stack.Status.LastUpdate.State != shared.SucceededStackStateMessage {
		return errRequirementFailed
	}
	if req != nil && req.SucceededWithinDuration != nil {
		lastRun := stack.Status.LastUpdate.LastResyncTime
		elapsed := time.Since(lastRun.Time)
		if elapsed > req.SucceededWithinDuration.Duration {
			return &errRequirementOutOfDate{LastUpdateName: stack.Status.LastUpdate.Name, TimeElapsed: elapsed}
		}
	}
	return nil
}

// ReconcileRequestedPredicate filters (returns true) for resources that are updated with a new or
// amended annotation value at `ReconcileRequestAnnotation`.
//
// Reconciliation request protocol:
//
// This gives a means of prompting the controller to reconsider a resource that otherwise might not
// be queued, e.g., because it has already reached a success state. This is useful for command-line
// tooling (e.g., you can trigger updates with `kubectl annotate`), and is the mechanism used to
// requeue prerequisites that are not up to date.
//
// The protocol works like this:

//   - when you want the object to be considered for reconciliation, annotate it with the key
//     `shared.ReconcileRequestAnnotation` and any likely-to-be-unique value. This causes the object
//     to be queued for consideration by the controller;
//   - the controller shall save the value of the annotation to `.status.observedReconcileRequest`
//     whenever it processes a resource. This is so you can check the
//     status to see whether the annotation has been seen (similar to `.status.observedGeneration`).
//
// This protocol is the same mechanism used by many Flux controllers, as explained at
// https://pkg.go.dev/github.com/fluxcd/pkg/runtime/predicates#ReconcileRequestedPredicate and
// related documentation.
type ReconcileRequestedPredicate struct {
	predicate.Funcs
}

func getReconcileRequestAnnotation(obj client.Object) (string, bool) {
	r, ok := obj.GetAnnotations()[shared.ReconcileRequestAnnotation]
	return r, ok
}

// Update filters update events based on whether the request reconciliation annotation has been
// added or amended.
func (p ReconcileRequestedPredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	vNew, _ := getReconcileRequestAnnotation(e.ObjectNew)
	vOld, _ := getReconcileRequestAnnotation(e.ObjectOld)
	return vNew != vOld
}

type stackReadyPredicate struct{}

func isStackReady(s *pulumiv1.Stack) bool {
	if s == nil || s.Generation != s.Status.ObservedGeneration {
		return false
	}
	syncRequest, _ := getReconcileRequestAnnotation(s)
	if syncRequest != s.Status.ObservedReconcileRequest {
		return false
	}
	return meta.IsStatusConditionTrue(s.Status.Conditions, pulumiv1.ReadyCondition)
}

var _ predicate.Predicate = &stackReadyPredicate{}

func (stackReadyPredicate) Create(e event.CreateEvent) bool {
	return isStackReady(e.Object.(*pulumiv1.Stack))
}

func (stackReadyPredicate) Delete(_ event.DeleteEvent) bool {
	return true
}

func (stackReadyPredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	return !isStackReady(e.ObjectOld.(*pulumiv1.Stack)) && isStackReady(e.ObjectNew.(*pulumiv1.Stack))
}

func (stackReadyPredicate) Generic(_ event.GenericEvent) bool {
	return false
}

func isWorkspaceReady(ws *autov1alpha1.Workspace) bool {
	if ws == nil || !ws.DeletionTimestamp.IsZero() || ws.Generation != ws.Status.ObservedGeneration {
		return false
	}
	return meta.IsStatusConditionTrue(ws.Status.Conditions, autov1alpha1.WorkspaceReady)
}

func isWorkspaceStalled(ws *autov1alpha1.Workspace) bool {
	if ws == nil {
		return false
	}
	return meta.IsStatusConditionTrue(ws.Status.Conditions, autov1alpha1.WorkspaceStalled)
}

type workspaceReadyPredicate struct{}

var _ predicate.Predicate = &workspaceReadyPredicate{}

func (workspaceReadyPredicate) Create(e event.CreateEvent) bool {
	return isWorkspaceReady(e.Object.(*autov1alpha1.Workspace))
}

func (workspaceReadyPredicate) Delete(_ event.DeleteEvent) bool {
	return true
}

func (workspaceReadyPredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	oldWs := e.ObjectOld.(*autov1alpha1.Workspace)
	newWs := e.ObjectNew.(*autov1alpha1.Workspace)

	// Trigger reconciliation when workspace becomes ready
	if !isWorkspaceReady(oldWs) && isWorkspaceReady(newWs) {
		return true
	}

	// Trigger reconciliation when workspace becomes stalled
	if !isWorkspaceStalled(oldWs) && isWorkspaceStalled(newWs) {
		return true
	}

	// Trigger reconciliation when the workspace explains a new reason for not being ready,
	// so that the Stack can repeat it.
	if workspaceNotReadyReason(oldWs) != workspaceNotReadyReason(newWs) {
		return true
	}

	return false
}

func workspaceNotReadyReason(ws *autov1alpha1.Workspace) string {
	if ws == nil || ws.Generation != ws.Status.ObservedGeneration {
		return ""
	}
	cond := meta.FindStatusCondition(ws.Status.Conditions, autov1alpha1.WorkspaceReady)
	if cond == nil || cond.Status == metav1.ConditionTrue {
		return ""
	}
	return cond.Reason + ": " + cond.Message
}

func (workspaceReadyPredicate) Generic(_ event.GenericEvent) bool {
	return false
}

// isUpdateComplete reports whether an Update has reached a terminal state, meaning its result is
// final and can be absorbed into the owning Stack's status.
//
// This deliberately does not require .status.observedGeneration to match .metadata.generation.
// Nothing ever writes an Update's status again once it is Complete -- the update controller
// short-circuits on the Complete condition -- while the apiserver *does* bump generation when a
// deletion is blocked by a finalizer. So an Update that completes and is then deleted (by its
// TTL, or by a workspace cascade) ends up permanently at generation N+1 with observedGeneration
// N. Requiring them to match made such an Update look forever unfinished, which left the owning
// Stack waiting on it indefinitely and, because the Stack removes the finalizer only after
// absorbing the result, left the Update stuck Terminating as well.
//
// Ignoring observedGeneration is safe here because an Update's spec is never modified after
// creation, so a generation bump cannot mean the recorded result is stale.
// See https://github.com/pulumi/pulumi-kubernetes-operator/issues/1292.
func isUpdateComplete(update *autov1alpha1.Update) bool {
	if update == nil {
		return false
	}
	return meta.IsStatusConditionTrue(update.Status.Conditions, autov1alpha1.UpdateConditionTypeComplete)
}

type updateCompletePredicate struct{}

var _ predicate.Predicate = &updateCompletePredicate{}

func (updateCompletePredicate) Create(e event.CreateEvent) bool {
	return isUpdateComplete(e.Object.(*autov1alpha1.Update))
}

func (updateCompletePredicate) Delete(e event.DeleteEvent) bool {
	return true
}

func (updateCompletePredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	return !isUpdateComplete(e.ObjectOld.(*autov1alpha1.Update)) && isUpdateComplete(e.ObjectNew.(*autov1alpha1.Update))
}

func (updateCompletePredicate) Generic(e event.GenericEvent) bool {
	return false
}

// StackReconciler reconciles a Stack object
type StackReconciler struct {
	// This client, initialized using mgr.Client() above, is a split client
	// that reads objects from the cache and writes to the apiserver
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// APIReader reads directly from the apiserver, bypassing the cache. It is used to
	// confirm that an Update named by .status.currentUpdate is really gone, rather than
	// merely absent from a stale cache, before the reference is cleared.
	APIReader client.Reader

	// this is initialised by add(), to be available to Reconcile
	maybeWatchFluxSourceKind func(shared.FluxSourceReference) error
}

// StallError represents a problem that makes a Stack spec unprocessable, while otherwise being
// valid. For example: the spec refers to a secret in another namespace. This is used to signal
// "stall" failures within helpers -- that is, when the operator cannot process the object as it is
// specified.
type StallError struct {
	error
}

func newStallErrorf(format string, args ...interface{}) error {
	return StallError{fmt.Errorf(format, args...)}
}

var (
	errNamespaceIsolation       = newStallErrorf(`cross-namespace refs are not allowed; the Secret must be in the same namespace as the Stack`)
	errDeprecatedResourceRefEnv = newStallErrorf(`ref type "Env" is deprecated`)
	errDeprecatedResourceRefFS  = newStallErrorf(`ref type "FS" is deprecated`)
)

var errProgramNotFound = fmt.Errorf("unable to retrieve program for stack")

//+kubebuilder:rbac:groups=pulumi.com,resources=stacks,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=pulumi.com,resources=stacks/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=pulumi.com,resources=stacks/finalizers,verbs=update
//+kubebuilder:rbac:groups=pulumi.com,resources=programs,verbs=get;list;watch
//+kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=buckets,verbs=get;list;watch
//+kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=ocirepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=auto.pulumi.com,resources=workspaces,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=auto.pulumi.com,resources=updates,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=events,verbs=create;update;patch

// Reconcile reads that state of the cluster for a Stack object and makes changes based on the state read
// and what is in the Stack.Spec
func (r *StackReconciler) Reconcile(ctx context.Context, request ctrl.Request) (res ctrl.Result, reterr error) {
	log := ctrllog.FromContext(ctx)

	// Fetch the Stack instance
	instance := &pulumiv1.Stack{}
	err := r.Get(ctx, request.NamespacedName, instance)
	if err != nil {
		// Request object not found, could have been deleted after reconcile request.
		// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
		// Return and don't requeue
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	log = log.WithValues("revision", instance.ResourceVersion)
	log.Info("Reconciling Stack")

	// Update the observed generation and "reconcile request" of the object.
	instance.Status.ObservedGeneration = instance.GetGeneration()
	syncRequest, _ := getReconcileRequestAnnotation(instance)
	instance.Status.ObservedReconcileRequest = syncRequest

	// Check if the Stack instance is marked to be deleted, which is indicated by the deletion
	// timestamp being set.
	isStackMarkedToBeDeleted := instance.GetDeletionTimestamp() != nil

	// Runs before the early return below: a Stack that has released PulumiFinalizer can still
	// be held in Terminating by an Update that still carries PulumiFinalizer.
	sweepIncomplete, sweepErr := r.reapTerminatingUpdates(ctx, instance, request.Namespace)
	if sweepErr != nil {
		log.Error(sweepErr, "unable to release finalizers from deleted updates")
	}

	// If there's no finalizer, it's either been cleaned up, never been seen, or never gotten far
	// enough to need cleaning up.
	if isStackMarkedToBeDeleted && !slices.Contains(instance.GetFinalizers(), PulumiFinalizer) {
		// This is the last reconcile this Stack will get: nothing watches an Update that merely
		// kept its finalizer, so an unfinished sweep has to ask for its own retry or the Stack
		// stays in Terminating behind it.
		if sweepIncomplete {
			return reconcile.Result{RequeueAfter: updateCacheLagRequeue}, nil
		}
		return reconcile.Result{}, nil
	}
	if !isStackMarkedToBeDeleted && controllerutil.AddFinalizer(instance, PulumiFinalizer) {
		if err = r.Update(ctx, instance, client.FieldOwner(FieldManager)); err != nil {
			return reconcile.Result{}, fmt.Errorf("unable to add finalizer: %w", err)
		}
	}

	// This helper helps with updates, from here onwards.
	stack := instance.Spec
	sess := newStackReconcilerSession(log, stack, r.Client, r.Scheme, request.Namespace)

	// Plan a workspace object as an execution environment for the stack.
	// The workspace object is deleted during stack finalization.
	// Any problem here is unexpected, and treated as a controller error.
	err = sess.NewWorkspace(instance)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("unable to define workspace for stack: %w", err)
	}

	var toBeFinalized *autov1alpha1.Update
	saveStatus := func() error {
		applyConditions := make([]*metav1apply.ConditionApplyConfiguration, len(instance.Status.Conditions))
		for i := range instance.Status.Conditions {
			applyConditions[i] = conditionToApply(&instance.Status.Conditions[i])
		}
		statusApply := stackapply.StackStatus().
			WithObservedGeneration(instance.Status.ObservedGeneration).
			WithObservedReconcileRequest(instance.Status.ObservedReconcileRequest).
			WithConditions(applyConditions...)
		if instance.Status.Outputs != nil {
			statusApply = statusApply.WithOutputs(instance.Status.Outputs)
		}
		if instance.Status.LastUpdate != nil {
			statusApply = statusApply.WithLastUpdate(*instance.Status.LastUpdate)
		}
		if instance.Status.CurrentUpdate != nil {
			statusApply = statusApply.WithCurrentUpdate(*instance.Status.CurrentUpdate)
		}
		if instance.Status.ProjectInfo != nil {
			statusApply = statusApply.WithProjectInfo(*instance.Status.ProjectInfo)
		}
		if instance.Status.LastPathsEvaluatedCommit != "" {
			statusApply = statusApply.WithLastPathsEvaluatedCommit(instance.Status.LastPathsEvaluatedCommit)
		}
		patch := stackapply.Stack(instance.Name, instance.Namespace).WithStatus(statusApply)
		oldRevision := instance.ResourceVersion
		if err := r.Status().Patch(ctx, instance, &applyConfiguration{config: patch},
			client.FieldOwner(StackStatusFieldManager), client.ForceOwnership); err != nil {
			log.Error(err, "unable to save object status")
			return err
		}
		if instance.ResourceVersion != oldRevision {
			log = ctrllog.FromContext(ctx).WithValues("revision", instance.ResourceVersion)
			log.Info("Status updated",
				"observedGeneration", instance.Status.ObservedGeneration,
				"observedReconcileRequest", instance.Status.ObservedReconcileRequest,
				"lastUpdate", instance.Status.LastUpdate,
				"currentUpdate", instance.Status.CurrentUpdate,
				"conditions", instance.Status.Conditions)
		}
		if toBeFinalized != nil {
			// Remove the finalizer from the Update object using SSA. This is best-effort since
			// the status update (indicating the update was processed) has already completed.
			// A failure here is not lost: reapTerminatingUpdates picks up any Update left
			// holding the finalizer on a later reconcile. It must, because a TTL or cascade
			// delete cannot complete while the finalizer is present -- the object parks in
			// Terminating indefinitely.
			if err := r.removeUpdateFinalizer(ctx, toBeFinalized); err != nil {
				log.Error(err, "unable to remove finalizer from current update (best-effort)")
			}
			toBeFinalized = nil
		}
		return nil
	}

	// Check for an outstanding update, and absorb the result into status if the update is complete.
	if instance.Status.CurrentUpdate != nil {
		if err := sess.readCurrentUpdate(ctx, types.NamespacedName{
			Name:      instance.Status.CurrentUpdate.Name,
			Namespace: request.Namespace,
		}); err != nil {
			if apierrors.IsNotFound(err) {
				// The Update is missing from the cache. That is usually just cache lag, but it
				// can also mean the object is genuinely gone -- in which case no watch event
				// will ever arrive and waiting would wedge the Stack forever. Confirm against
				// the apiserver before deciding.
				missing, rerr := r.updateIsGone(ctx, types.NamespacedName{
					Name:      instance.Status.CurrentUpdate.Name,
					Namespace: request.Namespace,
				})
				if rerr != nil {
					return reconcile.Result{}, fmt.Errorf("confirming current update is gone: %w", rerr)
				}
				instance.Status.MarkReconcilingCondition(pulumiv1.ReconcilingProcessingReason, pulumiv1.ReconcilingProcessingUpdateMessage)
				if !missing {
					// The object does exist (possibly Terminating); the cache is behind. Retry
					// shortly rather than relying solely on a watch event we may have missed.
					log.Info("update object not in cache but present in the API; will retry",
						"Name", instance.Status.CurrentUpdate.Name)
					return reconcile.Result{RequeueAfter: updateCacheLagRequeue}, saveStatus()
				}
				return r.clearLostUpdate(ctx, instance, saveStatus)
			}
			return reconcile.Result{}, fmt.Errorf("get current update: %w", err)
		}

		if !isUpdateComplete(sess.update) {
			// Wait for the update to complete. The Update watch normally drives this, but
			// requeue on a slow timer as well so that an Update which never reaches a terminal
			// state cannot strand the Stack.
			instance.Status.MarkReconcilingCondition(pulumiv1.ReconcilingProcessingReason, pulumiv1.ReconcilingProcessingUpdateMessage)
			return reconcile.Result{RequeueAfter: updateInFlightRequeue}, saveStatus()
		}

		// The update is complete. If it failed, we need to mark the stack as failed.
		if meta.IsStatusConditionTrue(sess.update.Status.Conditions, autov1alpha1.UpdateConditionTypeFailed) {
			// The update failed. We need to mark the stack as failed.
			r.markStackFailed(sess, instance, instance.Status.CurrentUpdate, sess.update)
		} else {
			// The update succeeded.
			err := r.markStackSucceeded(ctx, instance, instance.Status.CurrentUpdate, sess.update)
			if err != nil {
				return reconcile.Result{}, fmt.Errorf("marking stack succeeded: %w", err)
			}
		}

		toBeFinalized = sess.update
		instance.Status.CurrentUpdate = nil
	}

	// We can exit early if there is no clean-up to do.
	// Preview stacks never create resources, so there's nothing to destroy.
	if isStackMarkedToBeDeleted && (!stack.DestroyOnFinalize || stack.Preview) {
		instance.Status.MarkReadyCondition()
		if err = saveStatus(); err != nil {
			return reconcile.Result{}, err
		}
		if controllerutil.RemoveFinalizer(instance, PulumiFinalizer) {
			return reconcile.Result{}, r.Update(ctx, instance, client.FieldOwner(FieldManager))
		}
		return reconcile.Result{}, nil
	}

	// This value is reported in .status, and is set from some property of the source -- whether
	// it's the actual commit, or some analogue.
	var currentCommit string

	// Set when currentCommit changes no path defined by .spec.paths.
	var filteredOut bool

	// Step 1. Resolve the source and perform some preliminary workspace setup (but without actually
	// creating the workspace yet, since it may or may not be needed).

	var usingProjectInfo bool
	// Check which kind of source we have.
	switch {
	case shouldUseProjectInfoWorkspaceForDestroy(instance):
		setProjectInfoSource(&sess.ws.Spec, instance.Status.ProjectInfo)
		usingProjectInfo = true
		log.Info("Using project-info workspace for destroy; skipping source resolution",
			"project", instance.Status.ProjectInfo.Name, "runtime", instance.Status.ProjectInfo.Runtime)
		currentCommit = ""

	case stack.GitSource != nil:
		auth, err := sess.resolveGitAuth(ctx)
		if err != nil {
			if gitauth.IsTransient(err) {
				instance.Status.MarkReconcilingCondition(pulumiv1.ReconcilingSourceUnavailableReason, err.Error())
				return reconcile.Result{RequeueAfter: max(sourceUnavailableRequeueWait, gitauth.RetryAfter(err))}, saveStatus()
			}
			emitEvent(r.Recorder, instance, pulumiv1.StackConfigInvalidEvent(), err.Error())
			instance.Status.MarkStalledCondition(pulumiv1.StalledSpecInvalidReason, err.Error())
			return reconcile.Result{}, saveStatus()
		}

		gs, err := NewGitSource(*stack.GitSource, auth)
		if err != nil {
			emitEvent(r.Recorder, instance, pulumiv1.StackConfigInvalidEvent(), err.Error())
			instance.Status.MarkStalledCondition(pulumiv1.StalledSpecInvalidReason, err.Error())
			return reconcile.Result{}, saveStatus()
		}

		currentCommit, err = gs.CurrentCommit(ctx)
		if err != nil {
			instance.Status.MarkStalledCondition(pulumiv1.StalledSourceUnavailableReason, err.Error())
			return reconcile.Result{RequeueAfter: sourceUnavailableRequeueWait}, saveStatus()
		}

		if len(stack.Paths) > 0 {
			switch {
			case instance.Status.LastPathsEvaluatedCommit == currentCommit:
				// Already decided about this commit on an earlier pass.
				filteredOut = true
			case !pathsRequireUpdate(ctx, log, gs, instance, currentCommit):
				filteredOut = true
				instance.Status.LastPathsEvaluatedCommit = currentCommit
				emitEvent(r.Recorder, instance, pulumiv1.StackCommitSkippedEvent(),
					"Commit %q changes no path defined by .spec.paths", currentCommit)
			}
		}

		err = sess.setupWorkspaceFromGitSource(ctx, currentCommit)
		if err != nil {
			log.Error(err, "Failed to setup Pulumi workspace with git source")
			return reconcile.Result{}, err
		}

	case stack.FluxSource != nil:
		fluxSource := stack.FluxSource

		// Watch this kind of source, if we haven't already.
		if err := r.maybeWatchFluxSourceKind(fluxSource.SourceRef); err != nil {
			reterr := fmt.Errorf("cannot process source reference: %w", err)
			instance.Status.MarkStalledCondition(pulumiv1.StalledSpecInvalidReason, reterr.Error())
			return reconcile.Result{}, saveStatus()
		}

		var sourceObject unstructured.Unstructured
		sourceObject.SetAPIVersion(fluxSource.SourceRef.APIVersion)
		sourceObject.SetKind(fluxSource.SourceRef.Kind)
		if err := r.Get(ctx, client.ObjectKey{
			Name:      fluxSource.SourceRef.Name,
			Namespace: request.Namespace,
		}, &sourceObject); err != nil {
			if apierrors.IsNotFound(err) {
				// The watch mechanism will requeue this when the source appears; we also
				// requeue on a timer as a safety net.
				reterr := fmt.Errorf("could not resolve sourceRef: %w", err)
				instance.Status.MarkStalledCondition(pulumiv1.StalledSourceUnavailableReason, reterr.Error())
				return reconcile.Result{RequeueAfter: sourceUnavailableRequeueWait}, saveStatus()
			}
			log.Error(err, "Failed to get Flux source", "Name", fluxSource.SourceRef.Name)
			return reconcile.Result{}, err
		}

		artifact, _, _ := getArtifact(sourceObject)
		if artifact == nil {
			// The watch mechanism will requeue this when the artifact appears; we also
			// requeue on a timer as a safety net.
			instance.Status.MarkStalledCondition(pulumiv1.StalledSourceUnavailableReason, "Flux source has no artifact")
			return reconcile.Result{RequeueAfter: sourceUnavailableRequeueWait}, saveStatus()
		}
		currentCommit = artifact.Revision
		if err := sess.SetupWorkspaceFromFluxSource(ctx, sourceObject, *artifact, fluxSource.Dir); err != nil {
			log.Error(err, "Failed to setup Pulumi workspace with flux source")
			return reconcile.Result{}, err
		}

	case stack.ProgramRef != nil:
		var program unstructured.Unstructured
		program.SetAPIVersion(pulumiv1.GroupVersion.String())
		program.SetKind("Program")
		if err := r.Get(ctx, client.ObjectKey{
			Name:      stack.ProgramRef.Name,
			Namespace: request.Namespace,
		}, &program); err != nil {
			if apierrors.IsNotFound(err) {
				// The watch mechanism will requeue this when the source appears; we also
				// requeue on a timer as a safety net.
				instance.Status.MarkStalledCondition(pulumiv1.StalledSourceUnavailableReason, errProgramNotFound.Error())
				return reconcile.Result{RequeueAfter: sourceUnavailableRequeueWait}, saveStatus()
			}
			log.Error(err, "Failed to get Program object", "Name", stack.ProgramRef.Name)
			return reconcile.Result{}, err
		}

		// The Program.status is setup to mimic a FluxSource, so we can use the same function to
		// initiate the workspace.
		artifact, _, _ := getArtifact(program)
		if artifact == nil {
			// The watch mechanism will requeue this when the artifact appears; we also
			// requeue on a timer as a safety net.
			instance.Status.MarkStalledCondition(pulumiv1.StalledSourceUnavailableReason, "Program has no artifact")
			return reconcile.Result{RequeueAfter: sourceUnavailableRequeueWait}, saveStatus()
		}
		currentCommit = artifact.Revision
		if err := sess.SetupWorkspaceFromFluxSource(ctx, program, *artifact, ""); err != nil {
			log.Error(err, "Failed to setup Pulumi workspace with Program source")
			return reconcile.Result{}, err
		}

	default:
		log.V(1).Info("No source specified")
		currentCommit = ""
	}

	// If there are extra environment variables, read them in now and use them for subsequent commands.
	err = sess.setupWorkspace(ctx, usingProjectInfo)
	if err != nil {
		var s StallError
		if errors.As(err, &s) {
			emitEvent(r.Recorder, instance, pulumiv1.StackConfigInvalidEvent(), s.Error())
			instance.Status.MarkStalledCondition(pulumiv1.StalledSpecInvalidReason, s.Error())
			return reconcile.Result{}, saveStatus()
		}
		log.Error(err, "Failed to setup Pulumi workspace")
		return reconcile.Result{}, err
	}
	sess.SetEnvs(ctx, stack.Envs, request.Namespace)
	sess.SetSecretEnvs(ctx, stack.SecretEnvs, request.Namespace)

	// Step 2: Evaluate whether an update is needed. If not, we transition to Ready.
	synced, updateMessage := isSynced(log, r.Recorder, instance, currentCommit, filteredOut)
	if synced {
		// We don't mark the stack as ready if its update failed so downstream
		// Stack dependencies aren't triggered.
		markStackResult(&instance.Status, maxUpdateFailures(instance))

		if isStackMarkedToBeDeleted {
			// Only finalize if the destroy succeeded; a failed destroy must retain the
			// finalizer and retry, not silently orphan the stack's resources.
			if instance.Status.LastUpdate.State != shared.SucceededStackStateMessage {
				log.Info("Destroy failed; retaining finalizer and retrying after backoff",
					"failures", instance.Status.LastUpdate.Failures, "message", instance.Status.LastUpdate.Message)
				requeueAfter := max(1*time.Second, time.Until(instance.Status.LastUpdate.LastResyncTime.Add(cooldown(instance))))
				return reconcile.Result{RequeueAfter: requeueAfter}, saveStatus()
			}

			log.Info("Stack was destroyed; finalizing now.")
			_ = saveStatus()
			if controllerutil.RemoveFinalizer(instance, PulumiFinalizer) {
				return reconcile.Result{}, r.Update(ctx, instance, client.FieldOwner(FieldManager))
			}
			return reconcile.Result{}, nil
		}

		// Requeue reconciliation as necessary to detect branch updates and
		// resyncs. The logic finds the smallest requeue time (if any) among various polling loops.
		requeueAfter := time.Duration(0)
		updateFailed := false

		// Try again with exponential backoff if the update failed, until the retry
		// limit is reached.
		if instance.Status.LastUpdate.State == shared.FailedStackStateMessage {
			updateFailed = true
			if instance.Status.LastUpdate.Failures < maxUpdateFailures(instance) {
				requeueAfter = max(1*time.Second, time.Until(instance.Status.LastUpdate.LastResyncTime.Add(cooldown(instance))))
			}
		}
		// Schedule another poll if ContinueResyncOnCommitMatch is set, for drift detection or to maintain dynamic resources.
		if instance.Status.LastUpdate.State == shared.SucceededStackStateMessage && sess.stack.ContinueResyncOnCommitMatch {
			requeueAfter = max(1*time.Second, time.Until(instance.Status.LastUpdate.LastResyncTime.Add(resyncFreq(instance))))
		}
		// Schedule another poll for source tracking.
		if stack.GitSource != nil {
			trackBranch := len(stack.Branch) > 0
			if trackBranch {
				// Reconcile every resyncFreq to check for new commits to the branch.
				pollFreq := resyncFreq(instance)
				log.Info("Commit hash unchanged. Will poll for new commits.", "pollFrequency", pollFreq)
				if requeueAfter > 0 {
					requeueAfter = max(1*time.Second, min(pollFreq, requeueAfter))
				} else {
					requeueAfter = max(1*time.Second, pollFreq)
				}
			} else {
				log.Info("Commit hash unchanged.")
			}
		} else if stack.FluxSource != nil {
			log.Info("Commit hash unchanged. Will wait for Source update or resync.")
		} else if stack.ProgramRef != nil {
			log.Info("Commit hash unchanged. Will wait for Program update or resync.")
		} else {
			log.Info("Not commit tracking. Will wait for resync.")
		}

		// Delete the workspace if the reclaim policy is set to delete.
		if !updateFailed && instance.Spec.WorkspaceReclaimPolicy == shared.WorkspaceReclaimDelete {
			// Remove the Update finalizer BEFORE deleting the workspace to avoid a race
			// condition: workspace deletion triggers cascade delete on the Update, which
			// would leave the Update stuck if the finalizer weren't removed yet.
			if toBeFinalized != nil {
				if err := r.removeUpdateFinalizer(ctx, toBeFinalized); err != nil {
					return reconcile.Result{}, fmt.Errorf("removing update finalizer before workspace deletion: %w", err)
				}
				toBeFinalized = nil
			}

			deleted, err := sess.DeleteWorkspace(ctx)
			if err != nil {
				return reconcile.Result{}, err
			}
			if deleted {
				log.Info("Deleted workspace as reclaim policy is set to delete")
				emitEvent(r.Recorder, instance, pulumiv1.WorkspaceDeletedEvent(), "Workspace deleted per reclaim policy")
			}
		}

		return reconcile.Result{RequeueAfter: requeueAfter}, saveStatus()
	}

	// Step 3: Check prerequisites, to make sure they are adequately up to date. Any prerequisite failing to
	// be met will cause this run to be abandoned and the stack under consideration to be resynced;
	// however, we go through all of the prerequisites anyway, so we can annotate all failing stacks
	// to be requeued themselves.
	var failedPrereqNames []string // in the case there's more than one, we report the names
	var failedPrereqErr error      // in case there's just one, we report the specific error

	for _, prereq := range instance.Spec.Prerequisites {
		// Skip prerequisite checks during deletion since dependencies are not relevant during destroy
		// (except if --run-program were used, but a missing prerequisite would block deletion forever).
		// In the future, some prerequisites might be marked as blockers even during deletion.
		if isStackMarkedToBeDeleted {
			continue
		}

		prereqStack := &pulumiv1.Stack{}
		key := types.NamespacedName{Name: prereq.Name, Namespace: instance.Namespace}
		err := r.Get(ctx, key, prereqStack)
		if err != nil {
			prereqErr := fmt.Errorf("unable to fetch prerequisite %q: %w", prereq.Name, err)
			if apierrors.IsNotFound(err) {
				failedPrereqNames = append(failedPrereqNames, prereq.Name)
				failedPrereqErr = prereqErr
				continue
			}
			sess.logger.Error(prereqErr, "unable to fetch prerequisite", "name", prereq.Name)
			return reconcile.Result{}, fmt.Errorf("fetching prerequisite: %w", err)
		}

		// does the prerequisite stack satisfy the requirements given?
		requireErr := isRequirementSatisfied(prereq.Requirement, prereqStack)
		if requireErr != nil {
			failedPrereqNames = append(failedPrereqNames, prereq.Name)
			failedPrereqErr = fmt.Errorf("prerequisite not satisfied for %q: %w", prereq.Name, requireErr)

			var errOutOfDate *errRequirementOutOfDate
			if errors.As(requireErr, &errOutOfDate) {
				// Touch the out-of-date stack so that it'll be resynced.
				// The value is arbitrary but here we base it on the name of the last update of that stack,
				// to trigger at least one subsequent update.
				// This touch is idempotent to avoid "spamming" the stack with new requests,
				// and won't thrash given multiple stacks having the same parent (with same or different schedules).
				v := fmt.Sprintf("after-%s", errOutOfDate.LastUpdateName)
				if prereqStack.GetAnnotations()[shared.ReconcileRequestAnnotation] != v {
					patch := stackapply.Stack(prereqStack.Name, prereqStack.Namespace).
						WithAnnotations(map[string]string{shared.ReconcileRequestAnnotation: v})
					if err := r.Patch(ctx, prereqStack, &applyConfiguration{config: patch},
						client.FieldOwner(PrerequisiteFieldManager), client.ForceOwnership); err != nil {
						// A conflict here may mean the prerequisite has been changed, or it's just been
						// run. In any case, requeueing this object means we'll see the new state of the
						// world next time around.
						return reconcile.Result{}, fmt.Errorf("annotating prerequisite to force resync: %w", err)
					}
					log.Info("Requested resync of prerequisite stack",
						"name", prereqStack.Name, "lastUpdateName", errOutOfDate.LastUpdateName, "age", errOutOfDate.TimeElapsed)
				}
			}
		}
	}

	if len(failedPrereqNames) > 1 {
		failedPrereqErr = fmt.Errorf("multiple prerequisites were not satisfied %s", strings.Join(failedPrereqNames, ", "))
	}
	if failedPrereqErr != nil {
		instance.Status.MarkReconcilingCondition(pulumiv1.ReconcilingPrerequisiteNotSatisfiedReason, failedPrereqErr.Error())
		// Rely on the watcher watching prerequisites to requeue this, rather than requeuing
		// explicitly.
		return reconcile.Result{}, saveStatus()
	}

	// Step 4: Create or update the workspace in which to run an update.

	instance.Status.MarkReconcilingCondition(pulumiv1.ReconcilingProcessingReason, pulumiv1.ReconcilingProcessingWorkspaceMessage)
	if err := saveStatus(); err != nil {
		// the status couldn't be updated, e.g. due to a conflct; try again later.
		return reconcile.Result{}, fmt.Errorf("unable to update the status: %w", err)
	}

	if err := sess.CreateWorkspace(ctx); err != nil {
		// A workspace can't be created in a deleting namespace, so destroy can't run.
		// Surface a Stalled condition and keep the finalizer rather than silently orphaning
		// resources. (An Event can't be emitted here: it too is a namespaced object the API
		// server rejects in a terminating namespace, so the condition is the only signal that
		// reaches the user.)
		if isStackMarkedToBeDeleted && apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
			detail := "the Pulumi backend"
			if instance.Status.LastUpdate != nil && instance.Status.LastUpdate.Permalink != "" {
				detail = string(instance.Status.LastUpdate.Permalink)
			}
			msg := fmt.Sprintf("namespace %q is terminating, so a workspace cannot be created to run "+
				"destroy; cloud resources will NOT be deleted and must be cleaned up manually (see %s). "+
				"The finalizer is retained to avoid silently orphaning resources. Once the resources are "+
				"handled, release the Stack with: kubectl patch stack %s -n %s --type=merge "+
				`-p '{"metadata":{"finalizers":[]}}'`,
				instance.Namespace, detail, instance.Name, instance.Namespace)
			instance.Status.MarkStalledCondition(pulumiv1.StalledNamespaceTerminatingReason, msg)
			return reconcile.Result{RequeueAfter: sourceUnavailableRequeueWait}, saveStatus()
		}
		log.Error(err, "cannot create workspace")
		return reconcile.Result{}, fmt.Errorf("unable to create workspace: %w", err)
	}
	if !isWorkspaceReady(sess.ws) {
		// Check if workspace is stalled and propagate to the stack
		stalledCond := meta.FindStatusCondition(sess.ws.Status.Conditions, autov1alpha1.WorkspaceStalled)
		if stalledCond != nil && stalledCond.Status == metav1.ConditionTrue {
			// Allow for stack deletion if no updates were made successfully.
			if isStackMarkedToBeDeleted && instance.Status.LastUpdate == nil {
				log.Info("Workspace is stalled during deletion with no prior successful update; removing finalizer",
					"reason", stalledCond.Reason, "message", stalledCond.Message)
				if controllerutil.RemoveFinalizer(instance, PulumiFinalizer) {
					return reconcile.Result{}, r.Update(ctx, instance, client.FieldOwner(FieldManager))
				}
				return reconcile.Result{}, nil
			}

			var reason string
			if stalledCond.Reason == "IncompatibleConfiguration" {
				reason = pulumiv1.StalledPulumiVersionTooLowReason
			} else {
				reason = pulumiv1.StalledWorkspaceFailedReason
			}
			msg := fmt.Sprintf("%s: %s", stalledCond.Reason, stalledCond.Message)
			log.Info("Workspace is stalled", "reason", stalledCond.Reason, "message", stalledCond.Message)
			instance.Status.MarkStalledCondition(reason, msg)
			return reconcile.Result{}, saveStatus()
		}
		reason, message := pulumiv1.ReconcilingProcessingReason, pulumiv1.ReconcilingProcessingWorkspaceMessage
		if sess.ws.Generation == sess.ws.Status.ObservedGeneration {
			if readyCond := meta.FindStatusCondition(sess.ws.Status.Conditions, autov1alpha1.WorkspaceReady); readyCond != nil {
				if readyCond.Reason != "" {
					reason = readyCond.Reason
				}
				if readyCond.Message != "" {
					message = readyCond.Message
				}
			}
		}
		instance.Status.MarkReconcilingCondition(reason, message)

		// watch the workspace for status updates
		log.V(1).Info("waiting for workspace to be ready", "reason", reason, "message", message)
		return reconcile.Result{}, saveStatus()
	}

	// Step 5: Create an Update object to run the update asynchronously

	instance.Status.MarkReconcilingCondition(pulumiv1.ReconcilingProcessingReason, pulumiv1.ReconcilingProcessingUpdateMessage)

	var update *autov1alpha1.Update
	if isStackMarkedToBeDeleted {
		update, err = sess.newDestroy(ctx, instance, updateMessage)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("unable to prepare update (destroy) for stack: %w", err)
		}
	} else if instance.Spec.Preview {
		update, err = sess.newUp(ctx, instance, autov1alpha1.PreviewType, updateMessage)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("unable to prepare update (preview) for stack: %w", err)
		}
	} else {
		update, err = sess.newUp(ctx, instance, autov1alpha1.UpType, updateMessage)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("unable to prepare update (up) for stack: %w", err)
		}
	}

	instance.Status.CurrentUpdate = &shared.CurrentStackUpdate{
		Generation:       instance.Generation,
		ReconcileRequest: syncRequest,
		Name:             update.Name,
		Commit:           currentCommit,
	}
	if err := saveStatus(); err != nil {
		// the status couldn't be updated, e.g. due to a conflct; try again later.
		return reconcile.Result{}, fmt.Errorf("unable to update the status: %w", err)
	}
	err = r.Create(ctx, update, client.FieldOwner(FieldManager))
	if err != nil {
		// the update object couldn't be created; remove the currentUpdate and try again later.
		// The status write must not be dropped: if it fails silently, .status.currentUpdate is
		// left naming an Update that may never exist, which wedges the Stack permanently.
		log.Error(err, "failed to create an Update for the stack; will retry later")
		instance.Status.CurrentUpdate = nil
		if serr := saveStatus(); serr != nil {
			return reconcile.Result{}, fmt.Errorf(
				"unable to create update for stack: %w (and clearing the current update failed: %w)", err, serr)
		}
		return reconcile.Result{}, fmt.Errorf("unable to create update for stack: %w", err)
	}

	// Apply a finalizer to the update object using SSA with a dedicated field manager.
	// This ensures the finalizer doesn't conflict with other operations and can be
	// removed cleanly even if the Update controller races with us.
	if err := r.addUpdateFinalizer(ctx, update); err != nil {
		log.Error(err, "failed to add finalizer to Update")
		// Delete the update since we couldn't finalize it properly
		_ = r.Delete(ctx, update)
		// As above, dropping this status write would leave .status.currentUpdate naming an
		// Update we just deleted, which wedges the Stack permanently.
		instance.Status.CurrentUpdate = nil
		if serr := saveStatus(); serr != nil {
			return reconcile.Result{}, fmt.Errorf(
				"unable to add finalizer to update: %w (and clearing the current update failed: %w)", err, serr)
		}
		return reconcile.Result{}, fmt.Errorf("unable to add finalizer to update: %w", err)
	}

	// Step 6: At this point, an update is running and will requeue the stack once it completes.
	return reconcile.Result{}, nil
}

const defaultMaxUpdateFailures int64 = 3

// maxUpdateFailures resolves how many times a failing update is retried before
// the operator gives up. Below the limit a failure is treated as transient: the
// Stack stays Reconciling and retries with backoff.
func maxUpdateFailures(stack *pulumiv1.Stack) int64 {
	if stack.Spec.MaxUpdateFailures != nil {
		return *stack.Spec.MaxUpdateFailures
	}
	return defaultMaxUpdateFailures
}

// markStackResult sets the ready-protocol condition from the outcome of the last update.
// A failed preview is reported distinctly from a failed up/refresh/destroy so consumers
// (e.g. ArgoCD health checks) can tell a bad proposed change apart from a failed live update.
func markStackResult(status *pulumiv1.StackStatus, maxFailures int64) {
	last := status.LastUpdate
	if last.State == shared.SucceededStackStateMessage {
		status.MarkReadyCondition()
		return
	}
	// The update failed. Once the retry limit is reached we stop retrying, so this
	// Stalled takes precedence over the per-type reasons below regardless of update type.
	if last.Failures >= maxFailures {
		status.MarkStalledCondition(pulumiv1.StalledUpdateFailedReason,
			fmt.Sprintf("%s failed %d times; not retrying until the spec or source changes", last.Type, last.Failures))
		return
	}
	// Still within the retry budget: surface a failed preview distinctly from a failed live update.
	if last.Type == autov1alpha1.PreviewType {
		status.MarkReconcilingCondition(pulumiv1.ReconcilingPreviewFailedReason,
			fmt.Sprintf("preview failed (%d attempt(s))", last.Failures))
		return
	}
	status.MarkReconcilingCondition(pulumiv1.ReconcilingRetryReason,
		fmt.Sprintf("%d update failure(s)", last.Failures))
}

// markStackFailed updates the status of the Stack object `instance` locally, to reflect a failure to process the stack.
func (r *StackReconciler) markStackFailed(sess *stackReconcilerSession, instance *pulumiv1.Stack, current *shared.CurrentStackUpdate, update *autov1alpha1.Update) {
	sess.logger.Info("Failed to update Stack", "Stack.Name", sess.stack.Stack, "Message", update.Status.Message)

	// Update Stack status with failed state
	last := instance.Status.LastUpdate
	instance.Status.LastUpdate = &shared.StackUpdateState{
		Generation:          current.Generation,
		ReconcileRequest:    current.ReconcileRequest,
		Name:                update.Name,
		Type:                update.Spec.Type,
		State:               shared.FailedStackStateMessage,
		Message:             update.Status.Message,
		LastAttemptedCommit: current.Commit,
		Permalink:           shared.Permalink(update.Status.Permalink),
		LastResyncTime:      metav1.Now(),
	}
	if last != nil {
		instance.Status.LastUpdate.LastSuccessfulCommit = last.LastSuccessfulCommit
	}
	if last != nil && last.Generation == current.Generation && last.ReconcileRequest == current.ReconcileRequest {
		instance.Status.LastUpdate.Failures = last.Failures + 1
	}

	emitEvent(r.Recorder, instance, pulumiv1.StackUpdateFailureEvent(), "Failed to update stack: %s", update.Status.Message)
}

func (r *StackReconciler) markStackSucceeded(ctx context.Context, instance *pulumiv1.Stack, current *shared.CurrentStackUpdate, update *autov1alpha1.Update) error {
	// Step 5. Capture outputs onto the resulting status object.
	if update.Status.Outputs != "" {
		secret := corev1.Secret{}
		err := r.Get(ctx, types.NamespacedName{Namespace: update.Namespace, Name: update.Status.Outputs}, &secret)
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("getting output secret: %w", err)
		}
		outputs := shared.StackOutputs{}
		secrets := []string{}
		if annotation, ok := secret.GetAnnotations()[auto.SecretOutputsAnnotation]; ok {
			err := json.Unmarshal([]byte(annotation), &secrets)
			if err != nil {
				return fmt.Errorf("unmarshaling output mask: %w", err)
			}
		}
		for _, key := range slices.Sorted(maps.Keys(secret.Data)) {
			if slices.Contains(secrets, key) {
				outputs[key] = apiextensionsv1.JSON{Raw: []byte(`"[secret]"`)}
			} else {
				outputs[key] = apiextensionsv1.JSON{Raw: json.RawMessage(secret.Data[key])}
			}
		}
		instance.Status.Outputs = outputs
	}

	instance.Status.LastUpdate = &shared.StackUpdateState{
		Generation:           current.Generation,
		ReconcileRequest:     current.ReconcileRequest,
		Name:                 update.Name,
		Type:                 update.Spec.Type,
		State:                shared.SucceededStackStateMessage,
		LastAttemptedCommit:  current.Commit,
		LastSuccessfulCommit: current.Commit,
		Permalink:            shared.Permalink(update.Status.Permalink),
		LastResyncTime:       metav1.Now(),
		Failures:             0,
	}

	instance.Status.LastPathsEvaluatedCommit = current.Commit

	applyProjectInfoToStack(instance, update)

	emitEvent(r.Recorder, instance, pulumiv1.StackUpdateSuccessfulEvent(), "Successfully updated stack")
	return nil
}

type stackReconcilerSession struct {
	logger     logr.Logger
	kubeClient client.Client
	scheme     *runtime.Scheme
	stack      shared.StackSpec
	namespace  string
	ws         *autov1alpha1.Workspace
	wss        *autov1alpha1.WorkspaceStack
	wspc       *corev1.Container
	update     *autov1alpha1.Update
}

// stringToJSON converts a string value to apiextensionsv1.JSON
func stringToJSON(s string) *apiextensionsv1.JSON {
	raw, _ := json.Marshal(s)
	return &apiextensionsv1.JSON{Raw: raw}
}

func newStackReconcilerSession(
	logger logr.Logger,
	stack shared.StackSpec,
	kubeClient client.Client,
	scheme *runtime.Scheme,
	namespace string,
) *stackReconcilerSession {
	return &stackReconcilerSession{
		logger:     logger,
		kubeClient: kubeClient,
		scheme:     scheme,
		stack:      stack,
		namespace:  namespace,
	}
}

// pathsRequireUpdate reports whether currentCommit changes a path defined by `.spec.paths`.
func pathsRequireUpdate(
	ctx context.Context,
	log logr.Logger,
	source Source,
	stack *pulumiv1.Stack,
	currentCommit string,
) bool {
	since := stack.Status.LastPathsEvaluatedCommit
	if since == "" {
		// Nothing to diff against yet; the first commit after paths is configured always runs.
		return true
	}

	filters, allExcludes, err := pathfilter.Compile(stack.Spec.Paths)
	if err != nil {
		log.Error(err, "Invalid .spec.paths; treating the commit as a change")
		return true
	}

	change, err := source.LatestChange(ctx)
	if err != nil {
		log.Error(err, "Cannot determine the changed paths; treating the commit as a change")
		return true
	}
	if change.Commit != currentCommit {
		log.V(1).Info("Branch moved while reconciling; treating the commit as a change",
			"resolved", currentCommit, "fetched", change.Commit)
		return true
	}
	if change.Parent != since {
		log.V(1).Info("Last evaluated commit is not this commit's parent; treating the commit as a change",
			"lastEvaluated", since, "parent", change.Parent)
		return true
	}

	for _, path := range change.Paths {
		if pathfilter.Matches(filters, allExcludes, path) {
			return true
		}
	}
	log.V(1).Info("Commit changes no path defined by .spec.paths",
		"commit", currentCommit, "changedPathCount", len(change.Paths))
	return false
}

// isSynced determines whether the stack is in sync with respect to the
// specification. i.e. the current spec generation has been applied, the update
// was successful, the latest commit has been applied, and (if resync is
// enabled) has been resynced recently.
// Returns true if synced, and a message describing the reason for the update if not synced.
func isSynced(
	log logr.Logger,
	recorder record.EventRecorder,
	stack *pulumiv1.Stack,
	currentCommit string,
	filteredOut bool,
) (bool, string) {
	if stack.Status.LastUpdate == nil {
		log.V(1).Info("Not synced: no last update")
		msg := "Initial stack update"
		emitEvent(recorder, stack, pulumiv1.StackUpdateDetectedEvent(), msg)
		return false, msg
	}

	if stack.Status.LastUpdate.Generation != stack.Generation {
		log.V(1).Info("Not synced: new generation")
		msg := fmt.Sprintf("New stack generation: %d", stack.Generation)
		if stack.DeletionTimestamp != nil {
			msg = "Stack marked for deletion"
		}
		emitEvent(recorder, stack, pulumiv1.StackUpdateDetectedEvent(), msg)
		return false, msg
	}

	syncRequest, _ := getReconcileRequestAnnotation(stack)
	if stack.Status.LastUpdate.ReconcileRequest != syncRequest {
		log.V(1).Info("Not synced: new sync request")
		msg := fmt.Sprintf("Sync request: %q", syncRequest)
		emitEvent(recorder, stack, pulumiv1.StackUpdateDetectedEvent(), msg)
		return false, msg
	}

	if stack.Status.LastUpdate.State == shared.SucceededStackStateMessage {
		if stack.DeletionTimestamp != nil {
			if stack.Status.LastUpdate.Type == autov1alpha1.DestroyType {
				return true, ""
			}
			msg := "Stack marked for deletion"
			emitEvent(recorder, stack, pulumiv1.StackUpdateDetectedEvent(), msg)
			return false, msg
		}
		if stack.Status.LastUpdate.LastSuccessfulCommit != currentCommit && !filteredOut {
			log.V(1).Info("Not synced: new commit", "current", currentCommit, "last", stack.Status.LastUpdate.LastSuccessfulCommit)
			msg := fmt.Sprintf("New commit detected: %q", currentCommit)
			emitEvent(recorder, stack, pulumiv1.StackUpdateDetectedEvent(), msg)
			return false, msg
		}
		if !stack.Spec.ContinueResyncOnCommitMatch {
			return true, ""
		}
		freq := resyncFreq(stack)
		if time.Since(stack.Status.LastUpdate.LastResyncTime.Time) >= freq {
			log.V(1).Info("Not synced: resync time elapsed")
			msg := fmt.Sprintf("Resync time elapsed: %v", freq)
			emitEvent(recorder, stack, pulumiv1.StackUpdateDetectedEvent(), msg)
			return false, msg
		}
		return true, ""
	}

	if stack.Status.LastUpdate.State == shared.FailedStackStateMessage {
		if stack.Status.LastUpdate.LastAttemptedCommit != currentCommit {
			log.V(1).Info("Not synced: new commit after update failure(s)", "current", currentCommit, "last", stack.Status.LastUpdate.LastAttemptedCommit)
			msg := fmt.Sprintf("New commit detected: %q", currentCommit)
			emitEvent(recorder, stack, pulumiv1.StackUpdateDetectedEvent(), msg)
			return false, msg
		}
		if stack.Status.LastUpdate.Failures >= maxUpdateFailures(stack) {
			// Retry limit reached with unchanged inputs; stop retrying.
			log.V(1).Info("Synced: update retry limit reached; not retrying until inputs change",
				"failures", stack.Status.LastUpdate.Failures)
			return true, ""
		}
		c := cooldown(stack)
		if time.Since(stack.Status.LastUpdate.LastResyncTime.Time) >= c {
			log.V(1).Info("Not synced: backoff time elapsed")
			msg := fmt.Sprintf("Backoff time elapsed: %v", c)
			emitEvent(recorder, stack, pulumiv1.StackUpdateDetectedEvent(), msg)
			return false, msg
		}
		return true, ""
	}

	// We should never get here; if we do the Update is in an unknown state so
	// don't trigger work for it.
	return true, ""
}

// shouldUseProjectInfoWorkspaceForDestroy reports whether the reconciler should
// provision a project-info workspace (no source fetch, project-info Pulumi.yaml derived from
// Status.ProjectInfo) and destroy from the saved state, rather than resolving
// the Stack's source. This decouples destroy from source availability — see #1222.
//
// All of the following must hold:
//   - the Stack is marked for deletion (a destroy is what we're being asked to do)
//   - destroyOnFinalize=true (the user actually wants a destroy on finalize)
//   - preview=false (preview never creates resources, so there's nothing to destroy)
//   - runProgram=false (runProgram=true explicitly requires the source to be runnable)
//   - Status.ProjectInfo is populated (we need project name+runtime to write the projectInfo)
func shouldUseProjectInfoWorkspaceForDestroy(stack *pulumiv1.Stack) bool {
	return stack.GetDeletionTimestamp() != nil &&
		stack.Spec.DestroyOnFinalize &&
		!stack.Spec.Preview &&
		!stack.Spec.RunProgram &&
		stack.Status.ProjectInfo != nil
}

// withoutSources returns a copy of the workspace template with its source fields removed,
// leaving the caller's template untouched.
func withoutSources(template shared.WorkspaceApplyConfiguration) shared.WorkspaceApplyConfiguration {
	if template.Spec == nil {
		return template
	}
	spec := *template.Spec
	spec.Git = nil
	spec.Flux = nil
	spec.Local = nil
	spec.ProjectInfo = nil
	template.Spec = &spec
	return template
}

func setProjectInfoSource(ws *autov1alpha1.WorkspaceSpec, info *shared.ProjectInfo) {
	ws.ProjectInfo = &autov1alpha1.ProjectInfoSource{
		Name:    info.Name,
		Runtime: info.Runtime,
	}
	ws.Git = nil
	ws.Flux = nil
	ws.Local = nil
}

func applyProjectInfoToStack(stack *pulumiv1.Stack, update *autov1alpha1.Update) {
	if update.Status.ProjectInfo == nil {
		return
	}
	stack.Status.ProjectInfo = &shared.ProjectInfo{
		Name:    update.Status.ProjectInfo.Name,
		Runtime: update.Status.ProjectInfo.Runtime,
	}
}

// cooldown returns the amount of time to wait before a failed Update should be
// retried. We start with a 10-second cooldown and triple that for each failed
// attempt, up to a max of 24 hours or the value specified in RetryMaxBackoffDurationSeconds.
// Failed Updates are considered synced while inside this cooldown period. A zero-value duration is returned if the
// update succeeded.
func cooldown(stack *pulumiv1.Stack) time.Duration {
	cooldown := time.Duration(0)
	if stack.Status.LastUpdate == nil {
		return cooldown
	}
	if stack.Status.LastUpdate.State == shared.FailedStackStateMessage {
		// https://go.dev/play/p/1lZdyrI7wzc
		backoff := wait.Backoff{
			Duration: 10 * time.Second,
			Factor:   3,
			Cap:      24 * time.Hour,
			Steps:    math.MaxInt,
			Jitter:   0,
		}
		if stack.Spec.RetryMaxBackoffDurationSeconds > 0 {
			backoff.Cap = time.Duration(stack.Spec.RetryMaxBackoffDurationSeconds) * time.Second
		}
		for f := stack.Status.LastUpdate.Failures; f > 0 && backoff.Steps > 0; f-- {
			backoff.Step()
		}
		cooldown = backoff.Step()
	}
	return cooldown
}

// resyncFreq determines how often a stack should be re-synced, for example to
// poll for new commits.
func resyncFreq(stack *pulumiv1.Stack) time.Duration {
	resyncFreq := time.Duration(stack.Spec.ResyncFrequencySeconds) * time.Second
	if resyncFreq.Seconds() < 60 {
		resyncFreq = 60 * time.Second
	}
	return resyncFreq
}

// SetEnvs populates the environment the stack run with values
// from an array of Kubernetes ConfigMaps in a Namespace.
func (sess *stackReconcilerSession) SetEnvs(ctx context.Context, configMapNames []string, _ string) {
	for _, name := range configMapNames {
		sess.ws.Spec.EnvFrom = append(sess.ws.Spec.EnvFrom, corev1.EnvFromSource{
			ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: name},
			},
		})
	}
}

// SetSecretEnvs populates the environment of the stack run with values
// from an array of Kubernetes Secrets in a Namespace.
func (sess *stackReconcilerSession) SetSecretEnvs(ctx context.Context, secretNames []string, _ string) {
	for _, name := range secretNames {
		sess.ws.Spec.EnvFrom = append(sess.ws.Spec.EnvFrom, corev1.EnvFromSource{
			SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: name},
			},
		})
	}
}

// SetEnvRefsForWorkspace populates environment variables for workspace using items in
// the EnvRefs field in the stack specification.
func (sess *stackReconcilerSession) SetEnvRefsForWorkspace(ctx context.Context) error {
	envRefs := sess.stack.EnvRefs

	// envRefs is an unordered map, but we need to constrct env vars
	// deterministically to not thrash our underlying StatefulSet.
	keys := slices.Sorted(maps.Keys(envRefs))

	for _, key := range keys {
		ref := envRefs[key]

		value, valueFrom, err := sess.resolveResourceRefAsEnvVar(ctx, &ref)
		if err != nil {
			return fmt.Errorf("resolving env variable reference for %q: %w", key, err)
		}
		sess.ws.Spec.Env = append(sess.ws.Spec.Env, corev1.EnvVar{
			Name:      key,
			Value:     value,
			ValueFrom: valueFrom,
		})
	}
	return nil
}

func (sess *stackReconcilerSession) resolveResourceRefAsEnvVar(_ context.Context, ref *shared.ResourceRef) (string, *corev1.EnvVarSource, error) {
	switch ref.SelectorType {
	case shared.ResourceSelectorLiteral:
		if ref.LiteralRef != nil {
			return ref.LiteralRef.Value, nil, nil
		}
		return "", nil, errors.New("missing literal reference in ResourceRef")
	case shared.ResourceSelectorSecret:
		if ref.SecretRef != nil {
			// enforce namespace isolation
			if ref.SecretRef.Namespace != "" && ref.SecretRef.Namespace != sess.namespace {
				return "", nil, errNamespaceIsolation
			}
			return "", &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: ref.SecretRef.Name},
					Key:                  ref.SecretRef.Key,
				},
			}, nil
		}
		return "", nil, errors.New("missing secret reference in ResourceRef")
	case shared.ResourceSelectorEnv:
		// secure-by-default: do not read from the operator's own environment
		return "", nil, errDeprecatedResourceRefEnv
	case shared.ResourceSelectorFS:
		// secure-by-default: do not read from the operator's own filesystem
		return "", nil, errDeprecatedResourceRefFS
	default:
		return "", nil, fmt.Errorf("unsupported selector type: %v", ref.SelectorType)
	}
}

// makeRefVolumeName returns the pod volume name that mounts a referenced Secret or
// ConfigMap. Object names are DNS-1123 subdomains, but volume names must be DNS-1123
// labels: https://kubernetes.io/docs/concepts/overview/working-with-objects/names/
func makeRefVolumeName(prefix, name string) string {
	volumeName := prefix + name
	if len(validation.IsDNS1123Label(volumeName)) == 0 {
		return volumeName
	}
	volumeName = strings.ReplaceAll(volumeName, ".", "-")

	// Add a hash suffix to avoid collisions from sanitization.
	sum := sha256.Sum256([]byte(name))
	suffix := "-" + hex.EncodeToString(sum[:])[:10]

	maxLen := validation.DNS1123LabelMaxLength - len(suffix)
	if len(volumeName) > maxLen {
		volumeName = volumeName[:maxLen]
	}
	return volumeName + suffix
}

func makeSecretRefMountPath(secretRef *shared.SecretSelector) string {
	return "/var/run/secrets/stacks.pulumi.com/secrets/" + secretRef.Name
}

func (sess *stackReconcilerSession) resolveResourceRefAsConfigItem(_ context.Context, ref *shared.ResourceRef) (*apiextensionsv1.JSON, *autov1alpha1.ConfigValueFrom, error) {
	switch ref.SelectorType {
	case shared.ResourceSelectorLiteral:
		if ref.LiteralRef != nil {
			return stringToJSON(ref.LiteralRef.Value), nil, nil
		}
		return nil, nil, errors.New("missing literal reference in ResourceRef")
	case shared.ResourceSelectorSecret:
		if ref.SecretRef != nil {
			// enforce namespace isolation
			if ref.SecretRef.Namespace != "" && ref.SecretRef.Namespace != sess.namespace {
				return nil, nil, errNamespaceIsolation
			}

			// mount the secret into the pulumi container
			volumeName := makeRefVolumeName("secret-", ref.SecretRef.Name)
			mountPath := makeSecretRefMountPath(ref.SecretRef)
			if !slices.ContainsFunc(sess.wspc.VolumeMounts, func(mnt corev1.VolumeMount) bool {
				return mnt.Name == volumeName
			}) {
				sess.wspc.VolumeMounts = append(sess.wspc.VolumeMounts, corev1.VolumeMount{
					Name:      volumeName,
					MountPath: mountPath,
				})
				sess.ws.Spec.PodTemplate.Spec.Volumes = append(sess.ws.Spec.PodTemplate.Spec.Volumes, corev1.Volume{
					Name: volumeName,
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName: ref.SecretRef.Name,
						},
					},
				})
			}
			return nil, &autov1alpha1.ConfigValueFrom{
				Path: path.Join(mountPath, ref.SecretRef.Key),
			}, nil
		}
		return nil, nil, errors.New("missing secret reference in ResourceRef")
	case shared.ResourceSelectorEnv:
		// secure-by-default: do not read from the operator's own environment
		return nil, nil, errDeprecatedResourceRefEnv
	case shared.ResourceSelectorFS:
		// secure-by-default: do not read from the operator's own filesystem
		return nil, nil, errDeprecatedResourceRefFS
	default:
		return nil, nil, fmt.Errorf("unsupported selector type: %v", ref.SelectorType)
	}
}

func makeConfigMapRefMountPath(configMapRef *shared.ConfigMapRef) string {
	return "/var/run/configmaps/stacks.pulumi.com/configmaps/" + configMapRef.Name
}

func (sess *stackReconcilerSession) resolveConfigMapRefAsConfigItem(_ context.Context, ref *shared.ConfigMapRef) (*apiextensionsv1.JSON, *autov1alpha1.ConfigValueFrom, error) {
	if ref == nil {
		return nil, nil, errors.New("missing ConfigMap reference")
	}

	// mount the configmap into the pulumi container
	volumeName := makeRefVolumeName("configmap-", ref.Name)
	mountPath := makeConfigMapRefMountPath(ref)
	if !slices.ContainsFunc(sess.wspc.VolumeMounts, func(mnt corev1.VolumeMount) bool {
		return mnt.Name == volumeName
	}) {
		sess.wspc.VolumeMounts = append(sess.wspc.VolumeMounts, corev1.VolumeMount{
			Name:      volumeName,
			MountPath: mountPath,
		})
		sess.ws.Spec.PodTemplate.Spec.Volumes = append(sess.ws.Spec.PodTemplate.Spec.Volumes, corev1.Volume{
			Name: volumeName,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: ref.Name},
				},
			},
		})
	}

	return nil, &autov1alpha1.ConfigValueFrom{
		Path: path.Join(mountPath, ref.Key),
		JSON: ref.JSON,
	}, nil
}

// resolveSecretResourceRef reads a referenced object and returns its value as
// a string. The v1 controller allowed env and filesystem references which no
// longer make sense in the v2 agent/manager model, so only secret refs are
// currently supported.
func (sess *stackReconcilerSession) resolveSecretResourceRef(ctx context.Context, ref *shared.ResourceRef) (string, error) {
	switch ref.SelectorType {
	case shared.ResourceSelectorSecret:
		if ref.SecretRef == nil {
			return "", errors.New("missing secret reference in ResourceRef")
		}
		var config corev1.Secret
		namespace := ref.SecretRef.Namespace
		if namespace == "" {
			namespace = sess.namespace
		}
		if namespace != sess.namespace {
			return "", errNamespaceIsolation
		}

		if err := sess.kubeClient.Get(ctx, types.NamespacedName{Name: ref.SecretRef.Name, Namespace: namespace}, &config); err != nil {
			return "", fmt.Errorf("unable to get secret %s/%s: %w", namespace, ref.SecretRef.Name, err)
		}
		secretVal, ok := config.Data[ref.SecretRef.Key]
		if !ok {
			return "", fmt.Errorf("no key %q found in secret %s/%s", ref.SecretRef.Key, namespace, ref.SecretRef.Name)
		}
		return string(secretVal), nil
	default:
		return "", fmt.Errorf("unsupported selector type %q; v2 supports Secret only", ref.SelectorType)
	}
}

func nameForWorkspace(stack *metav1.ObjectMeta) string {
	return stack.Name
}

// labelsForWorkspace returns the labels for the direct children of the stack (workspaces and updates).
func labelsForWorkspace(stack *metav1.ObjectMeta) map[string]string {
	return map[string]string{
		ComponentLabel: StackComponent,
		StackNameLabel: stack.Name,
	}
}

// NewWorkspace makes a new workspace for the given stack.
func (sess *stackReconcilerSession) NewWorkspace(stack *pulumiv1.Stack) error {
	labels := labelsForWorkspace(&stack.ObjectMeta)
	sess.ws = &autov1alpha1.Workspace{
		TypeMeta: metav1.TypeMeta{
			APIVersion: autov1alpha1.GroupVersion.String(),
			Kind:       "Workspace",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      nameForWorkspace(&stack.ObjectMeta),
			Namespace: sess.namespace,
			Labels:    labels,
		},
		Spec: autov1alpha1.WorkspaceSpec{
			PodTemplate: &autov1alpha1.EmbeddedPodTemplateSpec{
				Spec: &corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "pulumi",
						},
					},
				},
			},
		},
	}
	sess.wspc = &sess.ws.Spec.PodTemplate.Spec.Containers[0]

	if err := controllerutil.SetControllerReference(stack, sess.ws, sess.scheme); err != nil {
		return err
	}

	return nil
}

func (sess *stackReconcilerSession) CreateWorkspace(ctx context.Context) error {
	sess.ws.Spec.Stacks = append(sess.ws.Spec.Stacks, *sess.wss)

	if err := sess.kubeClient.Patch(ctx, sess.ws, client.Apply, client.FieldOwner(FieldManager)); err != nil {
		sess.logger.Error(err, "Failed to create workspace object")
		return err
	}
	return nil
}

// DeleteWorkspace deletes the workspace object and reports whether it existed. This is manually called when a
// Stack is successfully synced, and the Stack has a WorkspaceReclaimPolicy of Delete.
func (sess *stackReconcilerSession) DeleteWorkspace(ctx context.Context) (bool, error) {
	if err := sess.kubeClient.Delete(ctx, sess.ws); err != nil {
		if apierrors.IsNotFound(err) {
			sess.logger.V(1).Info("Workspace object not found; already deleted")
			return false, nil
		}

		sess.logger.Error(err, "Failed to delete workspace object")
		return false, err
	}
	return true, nil
}

// setupWorkspace sets all the extra configuration specified by the Stack object, after you have
// constructed a workspace from a source.
func (sess *stackReconcilerSession) setupWorkspace(ctx context.Context, usingProjectInfo bool) error {
	w := sess.ws
	if sess.stack.ServiceAccountName != "" {
		w.Spec.ServiceAccountName = sess.stack.ServiceAccountName
	}
	if sess.stack.Backend != "" {
		w.Spec.Env = append(w.Spec.Env, corev1.EnvVar{
			Name:  "PULUMI_BACKEND_URL",
			Value: sess.stack.Backend,
		})
	}
	if sess.stack.AccessTokenSecret != "" {
		w.Spec.Env = append(w.Spec.Env, corev1.EnvVar{
			Name: "PULUMI_ACCESS_TOKEN",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: sess.stack.AccessTokenSecret},
					Key:                  "accessToken",
				},
			},
		})
	}

	var err error
	if err = sess.SetEnvRefsForWorkspace(ctx); err != nil {
		return err
	}

	wss := &autov1alpha1.WorkspaceStack{
		Name:        sess.stack.Stack,
		Create:      ptr.To(!sess.stack.UseLocalStackOnly),
		Environment: sess.stack.Environment,
	}
	// Prefer the secretsProvider in the stack config. To override an existing stack to the default
	// secret provider, the stack's secretsProvider field needs to be set to 'default'
	if sess.stack.SecretsProvider != "" {
		// We must always make sure the secret provider is initialized in the workspace
		// before we set any configs. Otherwise secret provider will mysteriously reset.
		// https://github.com/pulumi/pulumi-kubernetes-operator/issues/135
		wss.SecretsProvider = &sess.stack.SecretsProvider
	}

	sess.wss = wss
	sess.logger.V(1).Info("Setting workspace stack", "stack", wss)

	// Update the stack config and secret config values.
	err = sess.UpdateConfig(ctx)
	if err != nil {
		sess.logger.Error(err, "failed to set stack config", "Stack.Name", sess.stack.Stack)
		return fmt.Errorf("failed to set stack config: %w", err)
	}

	// Apply the user's workspace spec as a merge patch on top of what we've
	// already generated.
	if sess.stack.WorkspaceTemplate != nil {
		template := *sess.stack.WorkspaceTemplate
		if usingProjectInfo {
			// Do not re-set source from template.
			template = withoutSources(template)
		}
		patched, err := patchObject(*sess.ws, template)
		if err != nil {
			return fmt.Errorf("patching workspace spec: %w", err)
		}
		sess.ws = patched
		for _, c := range sess.ws.Spec.PodTemplate.Spec.Containers {
			if c.Name == "pulumi" {
				sess.wspc = &c
				break
			}
		}
	}

	return nil
}

func (sess *stackReconcilerSession) UpdateConfig(ctx context.Context) error {
	ws := sess.wss

	// Handle inline config values (now supports JSON)
	for _, k := range slices.Sorted(maps.Keys(sess.stack.Config)) {
		jsonValue := sess.stack.Config[k]
		ws.Config = append(ws.Config, autov1alpha1.ConfigItem{
			Key:    k,
			Value:  &jsonValue,
			Secret: ptr.To(false),
		})
	}

	// Handle ConfigMap references (new field)
	for _, k := range slices.Sorted(maps.Keys(sess.stack.ConfigRef)) {
		ref := sess.stack.ConfigRef[k]
		value, valueFrom, err := sess.resolveConfigMapRefAsConfigItem(ctx, &ref)
		if err != nil {
			return fmt.Errorf("updating configRef for %q: %w", k, err)
		}
		ws.Config = append(ws.Config, autov1alpha1.ConfigItem{
			Key:       k,
			Value:     value,
			ValueFrom: valueFrom,
			Secret:    ptr.To(false),
		})
	}

	// Handle deprecated inline secrets
	for _, k := range slices.Sorted(maps.Keys(sess.stack.Secrets)) {
		ws.Config = append(ws.Config, autov1alpha1.ConfigItem{
			Key:    k,
			Value:  stringToJSON(sess.stack.Secrets[k]),
			Secret: ptr.To(true),
		})
	}

	// Handle secret references
	for _, k := range slices.Sorted(maps.Keys(sess.stack.SecretRefs)) {
		ref := sess.stack.SecretRefs[k]
		value, valueFrom, err := sess.resolveResourceRefAsConfigItem(ctx, &ref)
		if err != nil {
			return fmt.Errorf("updating secretRef for %q: %w", k, err)
		}
		ws.Config = append(ws.Config, autov1alpha1.ConfigItem{
			Key:       k,
			Value:     value,
			ValueFrom: valueFrom,
			Secret:    ptr.To(true),
		})
	}

	sess.logger.V(1).Info("Updated stack config", "Stack.Name", sess.stack.Stack, "config", ws.Config)
	return nil
}

// newUp runs `pulumi up` on the stack.
func (sess *stackReconcilerSession) newUp(_ context.Context, o *pulumiv1.Stack, typ autov1alpha1.UpdateType, message string) (*autov1alpha1.Update, error) {
	labels := labelsForWorkspace(&o.ObjectMeta)
	update := &autov1alpha1.Update{
		TypeMeta: metav1.TypeMeta{
			APIVersion: autov1alpha1.GroupVersion.String(),
			Kind:       "Update",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      makeUpdateName(o),
			Namespace: sess.namespace,
			Labels:    labels,
		},
		Spec: autov1alpha1.UpdateSpec{
			WorkspaceName:     sess.ws.Name,
			StackName:         sess.stack.Stack,
			Type:              typ,
			TtlAfterCompleted: &metav1.Duration{Duration: ttlForCompletedUpdate},
			Message:           ptr.To(message),
			// ExpectNoChanges:  ptr.To(o.Spec.ExpectNoRefreshChanges),
			Target:           o.Spec.Targets,
			TargetDependents: ptr.To(o.Spec.TargetDependents),
			Refresh:          ptr.To(o.Spec.Refresh),
		},
	}

	update, err := applyUpdateTemplate(o, update)
	if err != nil {
		return nil, err
	}

	if err := sess.setOwnerReferences(o, update); err != nil {
		return nil, err
	}

	return update, nil
}

// newDestroy runs `pulumi destroy` on the stack.
func (sess *stackReconcilerSession) newDestroy(_ context.Context, o *pulumiv1.Stack, message string) (*autov1alpha1.Update, error) {
	labels := labelsForWorkspace(&o.ObjectMeta)
	update := &autov1alpha1.Update{
		TypeMeta: metav1.TypeMeta{
			APIVersion: autov1alpha1.GroupVersion.String(),
			Kind:       "Update",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      makeUpdateName(o),
			Namespace: sess.namespace,
			Labels:    labels,
		},
		Spec: autov1alpha1.UpdateSpec{
			WorkspaceName:     sess.ws.Name,
			StackName:         sess.stack.Stack,
			Type:              autov1alpha1.DestroyType,
			TtlAfterCompleted: &metav1.Duration{Duration: ttlForCompletedUpdate},
			Message:           ptr.To(message),
			RunProgram:        ptr.To(o.Spec.RunProgram),
		},
	}

	update, err := applyUpdateTemplate(o, update)
	if err != nil {
		return nil, err
	}

	if err := sess.setOwnerReferences(o, update); err != nil {
		return nil, err
	}

	return update, nil
}

func applyUpdateTemplate(stack *pulumiv1.Stack, update *autov1alpha1.Update) (*autov1alpha1.Update, error) {
	// Apply the user's update spec as a merge patch on top of what we've already generated.
	if stack.Spec.UpdateTemplate != nil {
		patched, err := patchObject(*update, *stack.Spec.UpdateTemplate)
		if err != nil {
			return nil, fmt.Errorf("patching update spec: %w", err)
		}
		return patched, nil
	}
	return update, nil
}

func (sess *stackReconcilerSession) setOwnerReferences(o *pulumiv1.Stack, update *autov1alpha1.Update) error {
	// see "The Three Laws of Controllers":
	// https://github.com/kubernetes/design-proposals-archive/blob/acc25e14ca83dfda4f66d8cb1f1b491f26e78ffe/api-machinery/controller-ref.md#behavior

	// Set the workspace as the managing controller of the update.
	// If the workspace is deleted, the update would be a candidate for adoption by a replacement workspace.
	if err := controllerutil.SetControllerReference(sess.ws, update, sess.scheme); err != nil {
		return err
	}

	// Set the stack as an owner of the update. Updates should survive deletion of the Workspace,
	// to retain some history even if the workspace is deleted as an optimization.
	// The WithBlockOwnerDeletion option ensures that the owner reference is not removed eagerly in background deletion
	// of the stack, which would break the EnqueueRequestForOwner logic that triggers a new reconcile loop.
	if err := controllerutil.SetOwnerReference(o, update, sess.scheme, controllerutil.WithBlockOwnerDeletion(true)); err != nil {
		return err
	}
	return nil
}

func makeUpdateName(o *pulumiv1.Stack) string {
	return fmt.Sprintf("%s-%x", o.Name, time.Now().UnixMilli())
}

// updateIsGone reports whether the named Update is really absent, by reading straight from
// the apiserver rather than the (possibly stale) cache. An object that exists but is
// Terminating is reported as present: its deletion bumps .metadata.generation, which wakes
// the update controller, which drives it to a terminal state that this controller can then
// absorb normally.
func (r *StackReconciler) updateIsGone(ctx context.Context, name types.NamespacedName) (bool, error) {
	u := &autov1alpha1.Update{}
	err := r.APIReader.Get(ctx, name, u)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// clearLostUpdate releases a Stack whose .status.currentUpdate names an Update that no longer
// exists.
//
// .status.lastUpdate is deliberately left alone. The real outcome of the lost update is
// unknown -- most often it never ran at all -- so recording a synthetic failure would both
// misreport history and spend the Stack's retry budget (maxUpdateFailures) on an operator-side
// fault. Leaving it untouched lets isSynced correctly see the Stack as out of sync.
func (r *StackReconciler) clearLostUpdate(
	ctx context.Context,
	instance *pulumiv1.Stack,
	saveStatus func() error,
) (reconcile.Result, error) {
	log := ctrllog.FromContext(ctx)
	lostName := instance.Status.CurrentUpdate.Name

	log.Info("current update object no longer exists; clearing it and starting a new update",
		"Name", lostName)
	emitEvent(r.Recorder, instance, pulumiv1.StackUpdateLostEvent(),
		"The update %q no longer exists; its result could not be recorded. Starting a new update.", lostName)
	instance.Status.CurrentUpdate = nil
	if err := saveStatus(); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: updateCacheLagRequeue}, nil
}

// reapTerminatingUpdates removes this controller's finalizer from the Stack's Updates that are
// being deleted and have already reached a terminal state.
//
// The finalizer exists so that a completed Update survives long enough for the Stack to record
// its result. Once the Update is terminal that purpose is served, and holding on cannot help:
// there is no operation left to cancel, so an Update kept in Terminating is strictly worse than
// one that is gone. Updates that are not yet terminal are left alone -- the update controller
// marks those Canceled first, and this sweep collects them on a later pass.
//
// retryNeeded is true when an Update that met every condition above still has the finalizer,
// because the write to remove it failed.
func (r *StackReconciler) reapTerminatingUpdates(
	ctx context.Context, instance *pulumiv1.Stack, namespace string,
) (retryNeeded bool, err error) {
	log := ctrllog.FromContext(ctx)

	updates := &autov1alpha1.UpdateList{}
	if err := r.List(ctx, updates,
		client.InNamespace(namespace),
		client.MatchingLabels(labelsForWorkspace(&instance.ObjectMeta)),
	); err != nil {
		return true, err
	}

	var errs []error
	for i := range updates.Items {
		u := &updates.Items[i]
		if u.DeletionTimestamp.IsZero() || !slices.Contains(u.Finalizers, PulumiFinalizer) {
			continue
		}
		// Don't release the update we are still waiting on a result from.
		if instance.Status.CurrentUpdate != nil && instance.Status.CurrentUpdate.Name == u.Name {
			continue
		}
		if !isUpdateComplete(u) {
			continue
		}
		log.Info("Releasing finalizer from a deleted update", "Name", u.Name)
		if !controllerutil.RemoveFinalizer(u, PulumiFinalizer) {
			continue
		}
		if err := r.Update(ctx, u, client.FieldOwner(FieldManager)); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			if apierrors.IsConflict(err) {
				// Someone else wrote first. The finalizer is still there, so ask to come back.
				retryNeeded = true
				continue
			}
			errs = append(errs, fmt.Errorf("releasing finalizer from update %q: %w", u.Name, err))
		}
	}
	if len(errs) > 0 {
		retryNeeded = true
	}
	return retryNeeded, errors.Join(errs...)
}

func (sess *stackReconcilerSession) readCurrentUpdate(ctx context.Context, name types.NamespacedName) error {
	u := &autov1alpha1.Update{}
	if err := sess.kubeClient.Get(ctx, name, u); err != nil {
		return err
	}
	sess.update = u
	return nil
}

func patchObject[T any, V any](base T, patch V) (*T, error) {
	baseBytes, err := json.Marshal(base)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal JSON for base: %w", err)
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal JSON for workspace template: %w", err)
	}

	// Calculate the patch result.
	var result T
	jsonResultBytes, err := strategicpatch.StrategicMergePatch(baseBytes, patchBytes, &result)
	if err != nil {
		return nil, fmt.Errorf("failed to generate merge patch for workspace template: %w", err)
	}
	if err := json.Unmarshal(jsonResultBytes, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal merged workspace template: %w", err)
	}

	return &result, nil
}

// finalizerAddedPredicate detects when a finalizer is added to an object.
// It is used to suppress reconciliation when the stack controller adds its finalizer, which causes
// a generation change that would otherwise trigger reconciliation.
type finalizerAddedPredicate struct{}

var _ predicate.Predicate = &finalizerAddedPredicate{}

func (p *finalizerAddedPredicate) Create(_ event.CreateEvent) bool {
	return false
}

func (p *finalizerAddedPredicate) Delete(_ event.DeleteEvent) bool {
	return false
}

func (p *finalizerAddedPredicate) Update(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	return !controllerutil.ContainsFinalizer(e.ObjectOld, PulumiFinalizer) && controllerutil.ContainsFinalizer(e.ObjectNew, PulumiFinalizer)
}

func (p *finalizerAddedPredicate) Generic(_ event.GenericEvent) bool {
	return false
}

type applyConfiguration struct {
	config any
}

func (a applyConfiguration) Type() types.PatchType {
	return types.ApplyPatchType
}

func (a applyConfiguration) Data(_ client.Object) ([]byte, error) {
	return json.Marshal(a.config)
}

func conditionToApply(c *metav1.Condition) *metav1apply.ConditionApplyConfiguration {
	ac := metav1apply.Condition().
		WithType(c.Type).
		WithStatus(c.Status).
		WithLastTransitionTime(c.LastTransitionTime).
		WithReason(c.Reason).
		WithMessage(c.Message)
	if c.ObservedGeneration != 0 {
		ac = ac.WithObservedGeneration(c.ObservedGeneration)
	}
	return ac
}

func (r *StackReconciler) addUpdateFinalizer(ctx context.Context, update *autov1alpha1.Update) error {
	patch := updateapply.Update(update.Name, update.Namespace).WithFinalizers(PulumiFinalizer)
	return r.Patch(ctx, update, &applyConfiguration{
		config: patch,
	}, client.FieldOwner(StackFinalizerFieldManager))
}

func (r *StackReconciler) removeUpdateFinalizer(ctx context.Context, update *autov1alpha1.Update) error {
	log := ctrllog.FromContext(ctx)
	patch := updateapply.Update(update.Name, update.Namespace)
	err := r.Patch(ctx, update, &applyConfiguration{
		config: patch,
	}, client.FieldOwner(StackFinalizerFieldManager))
	if apierrors.IsNotFound(err) {
		log.V(1).Info("Update object already deleted, skipping finalizer removal")
		return nil
	}
	return err
}

// isFinalizerOwnedByLegacyManager checks if the PulumiFinalizer is owned by the old
// field manager (FieldManager) rather than the new one (StackFinalizerFieldManager).
func isFinalizerOwnedByLegacyManager(update *autov1alpha1.Update) bool {
	for _, mf := range update.GetManagedFields() {
		if mf.Manager == FieldManager {
			// Check if this manager owns any finalizers.
			// The FieldsV1 contains the fields owned by this manager.
			if mf.FieldsV1 != nil {
				// FieldsV1 is JSON - we check if it mentions finalizers
				raw := string(mf.FieldsV1.Raw)
				if strings.Contains(raw, "finalizers") {
					return true
				}
			}
		}
	}
	return false
}
