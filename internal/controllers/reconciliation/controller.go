package reconciliation

import (
	"context"
	"encoding/json"
	goerrors "errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/cel-go/cel"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	apiv1 "github.com/Azure/eno/api/v1"
	"github.com/Azure/eno/internal/flowcontrol"
	"github.com/Azure/eno/internal/manager"
	"github.com/Azure/eno/internal/resource"
	"github.com/go-logr/logr"
)

type Options struct {
	Manager        ctrl.Manager
	WriteBuffer    *flowcontrol.ResourceSliceWriteBuffer
	Downstream     *rest.Config
	ResourceFilter cel.Program

	EnableTombstoneRecovery bool
	DisableServerSideApply  bool
	FailOpen                bool
	MigratingFieldManagers  []string
	MigratingFields         []string

	Timeout                  time.Duration
	ReadinessPollInterval    time.Duration
	MinReconcileInterval     time.Duration
	DefaultReconcileInterval time.Duration

	MaxConcurrentReconciles int
}

type Controller struct {
	client                   client.Client
	writeBuffer              *flowcontrol.ResourceSliceWriteBuffer
	resourceClient           *resource.Cache
	resourceFilter           cel.Program
	timeout                  time.Duration
	readinessPollInterval    time.Duration
	upstreamClient           client.Client
	minReconcileInterval     time.Duration
	defaultReconcileInterval time.Duration
	disableSSA               bool
	failOpen                 bool
	migratingFieldManagers   []string
	migratingFields          []string
	maxConcurrentReconciles  int
}

func New(mgr ctrl.Manager, opts Options) error {
	upstreamClient, err := client.New(opts.Downstream, client.Options{
		Scheme: runtime.NewScheme(), // empty scheme since we shouldn't rely on compile-time types
	})
	if err != nil {
		return err
	}

	src, cache, err := newReconstitutionSource(mgr, opts.ResourceFilter, opts.EnableTombstoneRecovery)
	if err != nil {
		return err
	}

	c := &Controller{
		client:                   opts.Manager.GetClient(),
		writeBuffer:              opts.WriteBuffer,
		resourceClient:           cache,
		resourceFilter:           opts.ResourceFilter,
		timeout:                  opts.Timeout,
		readinessPollInterval:    opts.ReadinessPollInterval,
		upstreamClient:           upstreamClient,
		minReconcileInterval:     opts.MinReconcileInterval,
		defaultReconcileInterval: opts.DefaultReconcileInterval,
		disableSSA:               opts.DisableServerSideApply,
		failOpen:                 opts.FailOpen,
		migratingFieldManagers:   opts.MigratingFieldManagers,
		migratingFields:          opts.MigratingFields,
		maxConcurrentReconciles:  opts.MaxConcurrentReconciles,
	}

	reconciliationMaxConcurrent.Set(float64(opts.MaxConcurrentReconciles))

	return builder.TypedControllerManagedBy[resource.Request](mgr).
		Named("reconciliationController").
		WithLogConstructor(manager.NewTypedLogConstructor[*resource.Request](mgr, "reconciliationController")).
		WithOptions(controller.TypedOptions[resource.Request]{
			// Since this controller uses requeues as feedback instead of watches, the default
			// rate limiter's global 10 RPS token bucket quickly becomes a bottleneck.
			//
			// This rate limiter uses the same per-item rate limiter as the default, but without
			// the additional shared/global/non-item-scoped limiter.
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[resource.Request](5*time.Millisecond, 1000*time.Second),
			MaxConcurrentReconciles: c.maxConcurrentReconciles,
			// Build the workqueue ourselves so we can capture a reference to it for metrics relating to reconciliation
			// The constructor below is what controller-runtime would have called by default.
			NewQueue: func(name string, rl workqueue.TypedRateLimiter[resource.Request]) workqueue.TypedRateLimitingInterface[resource.Request] {
				q := workqueue.NewTypedRateLimitingQueueWithConfig(
					rl,
					workqueue.TypedRateLimitingQueueConfig[resource.Request]{Name: name},
				)
				setWorkqueueLenSource(q.Len)
				return q
			},
		}).
		WatchesRawSource(src).
		Complete(c)
}

// errStatusNotLoaded makes Reconcile return without writing status, so Visit can requeue the resource.
var errStatusNotLoaded = goerrors.New("resource status not loaded yet")

func (c *Controller) Reconcile(ctx context.Context, req resource.Request) (ctrl.Result, error) {
	reconciliationsInFlight.Inc()
	defer reconciliationsInFlight.Dec()

	logger := logr.FromContextOrDiscard(ctx)
	logger.Info("reconciling resource", "compositionName", req.Composition.Name, "compositionNamespace", req.Composition.Namespace, "resourceRef", req.Resource.String())

	comp := &apiv1.Composition{}
	err := c.client.Get(ctx, types.NamespacedName{Name: req.Composition.Name, Namespace: req.Composition.Namespace}, comp)
	if errors.IsNotFound(err) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		logger.Error(err, "failed to get composition")
		return ctrl.Result{}, err
	}
	synthesisUUID := comp.Status.GetCurrentSynthesisUUID()
	logger = logger.WithValues("compositionName", comp.Name, "compositionNamespace", comp.Namespace, "compositionGeneration", comp.Generation, "synthesisUUID", synthesisUUID,
		"operationID", comp.GetAzureOperationID(), "operationOrigin", comp.GetAzureOperationOrigin())
	ctx = logr.NewContext(ctx, logger)

	if comp.Status.CurrentSynthesis == nil {
		return ctrl.Result{}, nil // nothing to do
	}
	logger = logger.WithValues("synthesizerName", comp.Spec.Synthesizer.Name, "synthesizerGeneration", comp.Status.CurrentSynthesis.ObservedSynthesizerGeneration, "synthesisUUID", comp.Status.GetCurrentSynthesisUUID())
	ctx = logr.NewContext(ctx, logger)

	// Find the current and (optionally) previous desired states in the cache
	var prev *resource.Resource
	resource, visible, exists := c.resourceClient.Get(ctx, synthesisUUID, req.Resource)
	if !exists {
		logger.Info("resource not found in cache, skipping", "synthesisUUID", synthesisUUID)
		return ctrl.Result{}, nil
	}
	if !visible {
		logger.Info("resource currently not visible, skipping", "synthesisUUID", synthesisUUID)
		return ctrl.Result{}, nil
	}
	logger = logger.WithValues("resourceKind", resource.Ref.Kind, "resourceName", resource.Ref.Name, "resourceNamespace", resource.Ref.Namespace)
	ctx = logr.NewContext(ctx, logger)

	var previousSynthesisUUID string
	if syn := comp.Status.PreviousSynthesis; syn != nil {
		previousSynthesisUUID = syn.UUID
		prev, _, _ = c.resourceClient.Get(ctx, syn.UUID, req.Resource)
	}

	// Everything above only reads in-memory caches, so one line right before the first downstream apiserver call is enough to locate where a reconcile stopped.
	logger.Info("retrieved resource from cache", "previousSynthesisUUID", previousSynthesisUUID, "hasPrevious", prev != nil)
	snap, current, ready, modified, err := c.reconcileResource(ctx, comp, prev, resource)
	if goerrors.Is(err, errStatusNotLoaded) {
		logger.Info("resource status not loaded yet, waiting for the cache to requeue it")
		return ctrl.Result{}, nil
	}
	failingOpen := c.shouldFailOpen(snap, resource)
	if failingOpen {
		if err != nil {
			logger.Info("FailOpen - suppressing errors", "error", err)
		}
		err = nil
		modified = false
	}
	if err != nil {
		logger.Error(err, "resource reconciliation failed")
		c.writeBuffer.PatchStatusAsync(ctx, &resource.ManifestRef, patchResourceError(err))
		return ctrl.Result{}, err
	}
	if modified {
		logger.Info("resource was modified, requeueing")
		return ctrl.Result{Requeue: true}, nil
	}

	if shouldDeferDeletion(snap, current) {
		logger.Info("deferring deletion while eno.azure.io/disable-reconciliation-until is in effect")
		return ctrl.Result{RequeueAfter: wait.Jitter(c.readinessPollInterval, 0.1)}, nil
	}

	deleted := markResourceAsDeleted(current, snap, failingOpen)

	// For tombstones, confirmed deletion is the terminal readiness state. Explicit readiness checks cannot be evaluated after the target object has disappeared
	if snap != nil && snap.Deleted() && deleted && ready == nil {
		now := metav1.Now()
		ready = &now
		logger.Info("resource deletion is complete", "ready", ready)
	}

	c.writeBuffer.PatchStatusAsync(ctx, &resource.ManifestRef, patchResourceState(deleted, ready))
	return c.requeue(logger, snap, ready)
}

func (c *Controller) shouldFailOpen(snap *resource.Snapshot, resource *resource.Resource) bool {
	if snap != nil && snap.Deleted() && snap.ForegroundDeletion {
		return false
	}
	return (resource.FailOpen == nil && c.failOpen) || (resource.FailOpen != nil && *resource.FailOpen)
}

func (c *Controller) reconcileResource(ctx context.Context, comp *apiv1.Composition, prev *resource.Resource, resource *resource.Resource) (snap *resource.Snapshot, current *unstructured.Unstructured, ready *metav1.Time, modified bool, err error) {
	logger := logr.FromContextOrDiscard(ctx)

	// Fetch the current resource
	current, err = c.getCurrent(ctx, resource)
	if client.IgnoreNotFound(err) != nil && !isErrMissingNS(err) && !isErrNoKindMatch(err) {
		logger.Error(err, "failed to get current state")
		return nil, nil, nil, false, err
	}
	logger.Info("fetched current state of resource", "currentExists", current != nil)

	snap, err = resource.Snapshot(ctx, comp, current)
	if err != nil {
		logger.Error(err, "failed to create resource snapshot")
		return nil, nil, nil, false, fmt.Errorf("failed to create resource snapshot: %w", err)
	}

	status := resource.State()
	if snap.UpdateOnlyOnSynthesis {
		if status == nil {
			// The cache holds this synthesis but not its stored status yet, so a reconciler restart cannot be told
			// apart from a new synthesis. Visit requeues the resource once the status is loaded.
			return snap, current, nil, false, errStatusNotLoaded
		}
		if status.Reconciled {
			// Like Helm: once this synthesis is applied, keep later live changes until the next synthesis
			snap.DisableUpdates = true
		}
	}
	if snap.Deleted() {
		// The desired state is deletion. Normal object readiness expressions should no longer apply
		if status != nil {
			ready = status.Ready
		}
	} else {
		// Evaluate resource readiness
		// - Readiness checks are skipped when this version of the resource's desired state has already become ready
		// - Readiness checks are skipped when the resource hasn't changed since the last check
		// - Readiness defaults to true if no checks are given
		if status == nil || status.Ready == nil {
			readiness, ok := resource.ReadinessChecks.EvalOptionally(ctx, &apiv1.Composition{}, current)
			if ok {
				ready = &readiness.ReadyTime
				resource.ResetNotReadyReason()
				logger.Info("resource is ready", "readyTime", ready)
			} else {
				logResourceNotReady(ctx, logger, resource, current)
			}
		} else {
			ready = status.Ready
		}
	}

	if status := snap.OverrideStatus(); len(status) > 0 {
		logger = logger.WithValues("overrideStatus", status)
		ctx = logr.NewContext(ctx, logger)
	}

	modified, err = c.reconcileSnapshot(ctx, comp, prev, snap, current)
	if err != nil {
		logger.Error(err, "failed to reconcile resource snapshot")
	}
	return snap, current, ready, modified, err
}

func logResourceNotReady(ctx context.Context, logger logr.Logger, res *resource.Resource, current *unstructured.Unstructured) {
	if current == nil {
		if res.ObserveNotReadyReason("resource-does-not-exist") {
			logger.Info("resource is not ready because it does not exist yet")
		}
		return
	}

	unmetReadinessChecks := res.ReadinessChecks.Unsatisfied(ctx, &apiv1.Composition{}, current)
	conditions := summarizeConditions(current)

	// Only log on a transition (when the reason changes) to keep this off the hot path.
	reason := fmt.Sprintf("checks=%v|conditions=%v", unmetReadinessChecks, conditions)
	if !res.ObserveNotReadyReason(reason) {
		return
	}

	logger.Info("resource is not ready",
		"unmetReadinessChecks", unmetReadinessChecks,
		"conditions", conditions,
	)
}

// summarizeConditions returns the live resource's status.conditions (type/status/reason/message)
// so the not-ready log explains why the resource isn't ready (e.g. a Deployment's
// "MinimumReplicasUnavailable"). It returns nil when the resource reports no conditions.
func summarizeConditions(current *unstructured.Unstructured) []map[string]string {
	conditions, found, err := unstructured.NestedSlice(current.Object, "status", "conditions")
	if err != nil || !found {
		return nil
	}

	var summaries []map[string]string
	for _, raw := range conditions {
		cond, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		condType, _ := cond["type"].(string)
		condStatus, _ := cond["status"].(string)
		reason, _ := cond["reason"].(string)
		message, _ := cond["message"].(string)
		summaries = append(summaries, map[string]string{
			"type":    condType,
			"status":  condStatus,
			"reason":  reason,
			"message": message,
		})
	}
	return summaries
}

func (c *Controller) reconcileSnapshot(ctx context.Context, comp *apiv1.Composition, prev *resource.Resource, res *resource.Snapshot, current *unstructured.Unstructured) (bool, error) {
	if res.Disable || res.Paused {
		return false, nil
	}

	logger := logr.FromContextOrDiscard(ctx)
	start := time.Now()
	defer func() {
		reconciliationLatency.Observe(time.Since(start).Seconds())
	}()

	if res.Deleted() {
		if current == nil || current.GetDeletionTimestamp() != nil || (res.Orphan && comp.DeletionTimestamp != nil) || (comp.Labels != nil && comp.Labels["eno.azure.io/symphony-deleting"] == "true") {
			return false, nil // already deleted - nothing to do
		}

		reconciliationActions.WithLabelValues("delete").Inc()
		err := c.upstreamClient.Delete(ctx, current)
		if err != nil {
			return true, client.IgnoreNotFound(fmt.Errorf("deleting resource: %w", err))
		}
		logger.Info("deleted resource")
		return true, nil
	}

	patchJson, isPatch, err := res.Patch()
	if err != nil {
		return false, fmt.Errorf("building patch: %w", err)
	}
	if isPatch && current == nil {
		logger.Info("resource doesn't exist - skipping patch")
		return false, nil
	}

	// Create the resource when it doesn't exist, should exist, and wouldn't be created later by server-side apply
	if current == nil && (res.DisableUpdates || res.Replace || c.disableSSA) {
		reconciliationActions.WithLabelValues("create").Inc()
		err := c.upstreamClient.Create(ctx, res.Unstructured())
		if err != nil {
			return false, fmt.Errorf("creating resource: %w", err)
		}
		logger.Info("created resource")
		return true, nil
	}

	if res.DisableUpdates {
		return false, nil
	}

	// Apply Eno patches
	if isPatch {
		if patchJson == nil {
			return false, nil // patch is empty
		}

		reconciliationActions.WithLabelValues("patch").Inc()
		updated := current.DeepCopy()
		err := c.upstreamClient.Patch(ctx, updated, client.RawPatch(types.JSONPatchType, patchJson))
		if err != nil {
			logger.Error(err, "failed to patch resource")
			return false, fmt.Errorf("applying patch: %w", err)
		}
		if updated.GetResourceVersion() == current.GetResourceVersion() {
			logger.Info("resource didn't change after patch")
			return false, nil
		}
		logger.Info("patched resource", "resourceVersion", updated.GetResourceVersion())
		return true, nil
	}

	// Dry-run the update to see if it's needed
	if !c.disableSSA {
		// One-shot migration of managedFields ownership from configured legacy
		// managers into eno's Apply entry, scoped to the configured field
		// prefixes. NormalizeConflictingManagers returns modified=true only
		// while a legacy manager still owns an allowed field, so subsequent
		// reconciles short-circuit once ownership is transferred.
		if current != nil && len(c.migratingFieldManagers) > 0 && len(c.migratingFields) > 0 {
			normalized := current.DeepCopy()
			modified, err := resource.NormalizeConflictingManagers(ctx, normalized, c.migratingFieldManagers, c.migratingFields)
			if err != nil {
				return false, fmt.Errorf("computing managedFields migration: %w", err)
			}
			if modified {
				patch, err := json.Marshal([]map[string]any{
					{"op": "replace", "path": "/metadata/managedFields", "value": normalized.GetManagedFields()},
					// Optimistic lock: rejected with 409 if another writer raced us.
					{"op": "replace", "path": "/metadata/resourceVersion", "value": current.GetResourceVersion()},
				})
				if err != nil {
					return false, fmt.Errorf("marshalling managedFields migration patch: %w", err)
				}
				logger.Info("migrating managedFields ownership to eno",
					"managers", c.migratingFieldManagers,
					"fields", c.migratingFields)
				if err := c.upstreamClient.Patch(ctx, current.DeepCopy(), client.RawPatch(types.JSONPatchType, patch)); err != nil {
					return false, fmt.Errorf("applying managedFields migration patch failed: %w", err)
				}
				current, err = c.getCurrent(ctx, res.Resource)
				if err != nil {
					logger.Error(err, "failed to get current resource after managedFields migration")
					return false, fmt.Errorf("re-fetching after managedFields migration failed: %w", err)
				}
				logger.Info("successfully migrated managedFields ownership to eno")
			}
		}
		dryRun, err := c.update(ctx, comp, prev, res, current, true)
		if err != nil {
			logger.Error(err, "dry-run update failed.")
			return false, fmt.Errorf("dry-run applying update: %w", err)
		}
		if resource.Compare(dryRun, current) {
			logger.Info("resource insync, no operation needed")
			return false, nil // in sync
		}

		// When using server side apply, make sure we haven't lost any managedFields metadata.
		// Eno should always remove fields that are no longer set by the synthesizer, even if another client messed with managedFields.
		if current != nil && prev != nil && !res.Replace {
			snap, err := prev.SnapshotWithOverrides(ctx, comp, current, res.Resource)
			if err != nil {
				logger.Error(err, "failed to get SnapshotWithOverrides")
				return false, fmt.Errorf("snapshotting previous version: %w", err)
			}
			dryRunPrev := snap.Unstructured()
			err = c.upstreamClient.Patch(ctx, dryRunPrev, client.Apply, client.ForceOwnership, client.FieldOwner("eno"), client.DryRunAll)
			if err != nil {
				logger.Error(err, "failed to get managedFields values")
				return false, fmt.Errorf("getting managed fields values for previous version: %w", err)
			}

			merged, fields, modified := resource.MergeEnoManagedFields(dryRunPrev.GetManagedFields(), current.GetManagedFields(), dryRun.GetManagedFields())
			if modified {
				current.SetManagedFields(merged)

				err := c.upstreamClient.Update(ctx, current, client.FieldOwner("eno"))
				if err != nil {
					logger.Error(err, "failed to update managed fields for resource")
					return false, fmt.Errorf("updating managed fields metadata: %w", err)
				}
				logger.Info("corrected drift in managed fields metadata", "fields", fields)
				return true, nil
			}
		}
	}

	// Do the actual non-dryrun update
	reconciliationActions.WithLabelValues("apply").Inc()
	updated, err := c.update(ctx, comp, prev, res, current, false)
	if err != nil {
		logger.Error(err, "failed when applying update")
		return false, fmt.Errorf("applying update: %w", err)
	}
	if current != nil && updated.GetResourceVersion() == current.GetResourceVersion() {
		logger.Info("resource didn't change after update")
		return false, nil
	}
	if current != nil {
		logger = logger.WithValues("oldResourceVersion", current.GetResourceVersion())
	}
	logger.Info("applied resource")
	return true, nil
}

func (c *Controller) update(ctx context.Context, comp *apiv1.Composition, previous *resource.Resource, resource *resource.Snapshot, current *unstructured.Unstructured, dryrun bool) (updated *unstructured.Unstructured, err error) {
	updated = resource.Unstructured()

	if current != nil {
		updated.SetResourceVersion(current.GetResourceVersion())
	}

	if resource.Replace {
		opts := []client.UpdateOption{}
		if dryrun {
			opts = append(opts, client.DryRunAll)
		}
		err = c.upstreamClient.Update(ctx, updated, opts...)
		return
	}

	opts := []client.PatchOption{}
	if dryrun {
		opts = append(opts, client.DryRunAll)
	}

	var patch client.Patch
	if c.disableSSA {
		patch, err = buildNonStrategicPatch(ctx, comp, previous, current)
		if err != nil {
			return nil, fmt.Errorf("building patch: %w", err)
		}
	} else {
		patch = client.Apply
		opts = append(opts, client.ForceOwnership, client.FieldOwner("eno"))
	}

	err = c.upstreamClient.Patch(ctx, updated, patch, opts...)
	return
}

func buildNonStrategicPatch(ctx context.Context, comp *apiv1.Composition, previous *resource.Resource, current *unstructured.Unstructured) (client.Patch, error) {
	var from *unstructured.Unstructured
	if previous == nil {
		from = &unstructured.Unstructured{Object: map[string]any{}}
	} else {
		snap, err := previous.Snapshot(ctx, comp, current)
		if err != nil {
			return nil, err
		}
		from = snap.Unstructured()
	}
	return client.MergeFrom(from), nil
}

func (c *Controller) getCurrent(ctx context.Context, resource *resource.Resource) (*unstructured.Unstructured, error) {
	current := &unstructured.Unstructured{}
	current.SetName(resource.Ref.Name)
	current.SetNamespace(resource.Ref.Namespace)
	current.SetKind(resource.GVK.Kind)
	current.SetAPIVersion(resource.GVK.GroupVersion().String())
	err := c.upstreamClient.Get(ctx, client.ObjectKeyFromObject(current), current)
	if err != nil {
		return nil, err
	}
	return current, nil
}

func (c *Controller) requeue(logger logr.Logger, resource *resource.Snapshot, ready *metav1.Time) (ctrl.Result, error) {
	pendingForegroundDeletion := resource != nil && resource.Deleted() && !resource.Disable && resource.ForegroundDeletion

	if ready == nil || pendingForegroundDeletion {
		return ctrl.Result{RequeueAfter: wait.Jitter(c.readinessPollInterval, 0.1)}, nil
	}

	if resource == nil || (resource.Deleted() && !resource.Disable) {
		return ctrl.Result{}, nil
	}

	// Determine the reconcile interval. An explicit eno.azure.io/reconcile-interval always
	// wins. When it's absent but the resource opts in via eno.azure.io/use-default-reconcile-interval,
	// fall back to the controller's default interval so drift (e.g. an accidental deletion of a
	// customer-visible resource) is corrected without waiting for the next synthesis.
	var interval time.Duration
	switch {
	case resource.ReconcileInterval != nil:
		interval = resource.ReconcileInterval.Duration
	case resource.UseDefaultReconcileInterval:
		interval = c.defaultReconcileInterval
	default:
		return ctrl.Result{}, nil
	}

	if interval < c.minReconcileInterval {
		logger.V(1).Info("reconcile interval is too small - using default", "latency", interval, "default", c.minReconcileInterval)
		interval = c.minReconcileInterval
	}
	return ctrl.Result{RequeueAfter: wait.Jitter(interval, 0.1)}, nil
}

func patchResourceState(deleted bool, ready *metav1.Time) flowcontrol.StatusPatchFn {
	return func(rs *apiv1.ResourceState) *apiv1.ResourceState {
		if rs != nil && rs.Deleted == deleted && rs.Reconciled && ptr.Deref(rs.Ready, metav1.Time{}) == ptr.Deref(ready, metav1.Time{}) {
			return nil
		}
		return &apiv1.ResourceState{
			Deleted:    deleted,
			Ready:      ready,
			Reconciled: true,
		}
	}
}

func patchResourceError(err error) flowcontrol.StatusPatchFn {
	return func(rs *apiv1.ResourceState) *apiv1.ResourceState {
		str := summarizeError(err)
		if rs != nil && (rs.Reconciled || (rs.ReconciliationError != nil && *rs.ReconciliationError == str)) {
			return nil
		}
		return &apiv1.ResourceState{
			Reconciled:          rs.Reconciled,
			Ready:               rs.Ready,
			Deleted:             rs.Deleted,
			ReconciliationError: &str,
		}
	}
}

func summarizeError(err error) string {
	statusErr := &errors.StatusError{}
	if err == nil || !goerrors.As(err, &statusErr) {
		return ""
	}
	status := statusErr.Status()

	// SSA is sloppy with the status codes
	if spl := strings.SplitAfter(status.Message, "failed to create typed patch object"); len(spl) > 1 {
		return strings.TrimSpace(spl[1])
	}

	switch status.Reason {
	case metav1.StatusReasonBadRequest,
		metav1.StatusReasonNotAcceptable,
		metav1.StatusReasonRequestEntityTooLarge,
		metav1.StatusReasonMethodNotAllowed,
		metav1.StatusReasonGone,
		metav1.StatusReasonForbidden,
		metav1.StatusReasonUnauthorized,
		metav1.StatusReasonInvalid,
		metav1.StatusReasonInternalError:
		return status.Message

	default:
		return ""
	}
}

// isErrMissingNS returns true when given the client-go error returned by mutating requests that do not include a namespace.
// Sadly, this error isn't exposed anywhere - it's just a plain string, so we have to do string matching here.
//
// https://github.com/kubernetes/kubernetes/blob/9edabd617945cd23111fd46cfc9a09fe37ed194a/staging/src/k8s.io/client-go/rest/request.go#L1048
func isErrMissingNS(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "an empty namespace may not be set")
}

func isErrNoKindMatch(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "no matches for kind")
}

// shouldDeferDeletion reports whether deleting the resource should wait until its eno.azure.io/disable-reconciliation-until pause expires.
// Marking a paused deletion as complete would let the next synthesis drop its tombstone and orphan the resource, so it's left pending instead.
func shouldDeferDeletion(snap *resource.Snapshot, current *unstructured.Unstructured) bool {
	if snap == nil || !snap.Paused {
		return false
	}

	// Deleted() is also true for permanently disabled resources. They keep being reported as done so later readiness groups aren't blocked.
	if snap.Disable {
		return false
	}

	// Nothing to defer once the object is already gone.
	if current == nil {
		return false
	}

	return snap.Deleted()
}

func markResourceAsDeleted(current *unstructured.Unstructured, snap *resource.Snapshot, failingOpen bool) bool {
	// Resource does not exist at all
	if current == nil {
		return true
	}

	// Resource has a deletion timestamp and is using background deletion
	if current.GetDeletionTimestamp() != nil && !snap.ForegroundDeletion {
		return true
	}

	// Orphaned or disabled resources should be reflected as deleted
	if snap.Deleted() && (snap.Orphan || snap.Disable || failingOpen) {
		return true
	}
	return false
}
