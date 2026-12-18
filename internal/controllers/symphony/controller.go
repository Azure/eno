package symphony

import (
	"context"
	"fmt"
	"slices"
	"sort"

	apiv1 "github.com/Azure/eno/api/v1"
	"github.com/Azure/eno/internal/manager"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const DefaultMaxConcurrentReconciles = 1

type symphonyController struct {
	client        client.Client
	noCacheClient client.Reader
}

func NewController(mgr ctrl.Manager) error {
	return NewControllerWithWorkers(mgr, DefaultMaxConcurrentReconciles)
}

func NewControllerWithWorkers(mgr ctrl.Manager, workers int) error {
	if workers < 1 {
		return fmt.Errorf("symphony controller worker count must be positive")
	}
	mgr.GetLogger().Info("configured symphony controller", "maxConcurrentReconciles", workers)
	return ctrl.NewControllerManagedBy(mgr).
		Named("symphonyController").
		For(&apiv1.Symphony{}).
		Owns(&apiv1.Composition{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: workers}).
		WithLogConstructor(manager.NewLogConstructor(mgr, "symphonyController")).
		Complete(&symphonyController{
			client:        mgr.GetClient(),
			noCacheClient: mgr.GetAPIReader(),
		})
}

func (c *symphonyController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := logr.FromContextOrDiscard(ctx)

	// Get the Symphony resource from the informer cache
	symph := &apiv1.Symphony{}
	err := c.client.Get(ctx, req.NamespacedName, symph)
	if errors.IsNotFound(err) {
		return ctrl.Result{}, nil
	}

	if err != nil {
		logger.Error(err, "failed to get symphony")
		return ctrl.Result{}, err
	}

	logger = logger.WithValues("symphonyName", symph.Name,
		"symphonyNamespace", symph.Namespace,
		"symphonyGeneration", symph.Generation,
		"operationID", symph.GetAzureOperationID(),
		"operationOrigin", symph.GetAzureOperationOrigin())
	ctx = logr.NewContext(ctx, logger)

	logger.Info("reconciling symphony", "variationCount", len(symph.Spec.Variations), "deleting", symph.DeletionTimestamp != nil)

	// Ensure that a finalizer is added to the Symphony resource for cleanup purposes
	// If the finalizer is not already present, add it, update the resource, and requeue
	// Reconciliation will continue after the requeue with finalizer present
	if controllerutil.AddFinalizer(symph, "eno.azure.io/cleanup") {
		err := c.client.Update(ctx, symph)
		if err != nil {
			logger.Error(err, "failed to add finalizer")
			return ctrl.Result{}, err
		}

		logger.Info("added cleanup finalizer to symphony")
		return ctrl.Result{}, nil
	}

	// Get the existing compositions associated with this Symphony resource
	existing := &apiv1.CompositionList{}
	err = c.client.List(ctx,
		existing,
		client.InNamespace(symph.Namespace),
		client.MatchingFields{
			manager.IdxCompositionsBySymphony: symph.Name,
		})
	if err != nil {
		logger.Error(err, "failed to list existing compositions")
		return ctrl.Result{}, err
	}

	logger = logger.WithValues("compositionCount", len(existing.Items))
	ctx = logr.NewContext(ctx, logger)

	// Remove Compositions that are no longer needed based on the current Symphony spec
	modified, err := c.reconcileReverse(ctx, symph, existing)
	if err != nil {
		logger.Error(err, "failed to reconcile reverse")
		return ctrl.Result{}, err
	}

	// If we modified any resources during reverse reconciliation, requeue to ensure consistency
	if modified {
		logger.Info("reconcile reverse modified resources, requeueing")
		return ctrl.Result{}, nil
	}

	// Remove finalizer when no compositions remain
	// DeletionTimestamp indicates that the Symphony resource is being deleted
	if symph.DeletionTimestamp != nil {
		logger.Info("symphony is being deleted", "remainingCompositions", len(existing.Items))
		if len(existing.Items) > 0 {
			logger.Info("waiting for compositions to be deleted", "remainingCompositions", len(existing.Items))
			return ctrl.Result{}, nil
		}

		if !controllerutil.RemoveFinalizer(symph, "eno.azure.io/cleanup") {
			logger.Info("finalizer was already removed from symphony")
			return ctrl.Result{}, nil
		}

		logger.Info("removing cleanup finalizer from symphony")
		err = c.client.Update(ctx, symph)
		if err != nil {
			logger.Error(err, "failed to remove finalizer")
			return ctrl.Result{}, err
		}

		logger.Info("removed cleanup finalizer from symphony")
		return ctrl.Result{}, nil
	}

	// Create or update Compositions based on the current Symphony spec
	modified, err = c.reconcileForward(ctx, symph, existing)
	if err != nil {
		logger.Error(err, "failed to reconcile forward")
		return ctrl.Result{}, err
	}

	// If we modified any resources during forward reconciliation, requeue to ensure consistency
	if modified {
		logger.Info("reconcile forward modified resources, requeueing")
		return ctrl.Result{}, nil
	}

	// Update the status of the Symphony
	err = c.syncStatus(ctx, symph, existing)
	if err != nil {
		logger.Error(err, "failed to sync status")
		return ctrl.Result{}, err
	}

	logger.Info("symphony reconciliation complete")
	return ctrl.Result{}, nil
}

// Remove Variations that are no longer part of the Symphony spec from existing Compositions
func (c *symphonyController) reconcileReverse(ctx context.Context, symph *apiv1.Symphony, comps *apiv1.CompositionList) (bool, error) {
	logger := logr.FromContextOrDiscard(ctx)
	const deletionLabelKey = "eno.azure.io/symphony-deleting"

	expectedSynths := map[string]struct{}{}
	for _, variation := range symph.Spec.Variations {
		expectedSynths[variation.Synthesizer.Name] = struct{}{}
	}

	// Delete compositions when their Variation is removed or their Symphony is being deleted.
	existingBySynthName := map[string][]*apiv1.Composition{}
	for _, comp := range comps.Items {
		comp := comp
		existingBySynthName[comp.Spec.Synthesizer.Name] = append(existingBySynthName[comp.Spec.Synthesizer.Name], &comp)

		hasVariation := slices.ContainsFunc(symph.Spec.Variations, func(vrn apiv1.Variation) bool {
			return vrn.Synthesizer.Name == comp.Spec.Synthesizer.Name
		})

		symphonyDeleting := symph.DeletionTimestamp != nil

		// Keep compositions that are still desired by an active Symphony.
		if hasVariation && !symphonyDeleting {
			continue
		}

		hasDeletionLabel := comp.Labels != nil && comp.Labels[deletionLabelKey] == "true"

		// When the Symphony is being deleted, label its Compositions before deleting them.
		// This requires two reconciliations: one to persist the label and another to delete.
		// When only a Variation is removed, delete its Composition without adding the label.
		needsDeletionLabel := symphonyDeleting && !hasDeletionLabel
		alreadyDeleted := comp.DeletionTimestamp != nil

		// Skip compositions already being deleted that do not need any label changes.
		if alreadyDeleted && !needsDeletionLabel {
			continue
		}

		// Add the deletion label if the Symphony is being deleted
		// This ensures that the composition is labeled for deletion before the actual delete operation.
		if needsDeletionLabel {
			logger.Info("labeling composition before deletion", "compositionName", comp.Name, "compositionNamespace", comp.Namespace, "reason", "symphony deletion")
			if comp.Labels == nil {
				comp.Labels = map[string]string{}
			}

			comp.Labels[deletionLabelKey] = "true"

			err := c.client.Update(ctx, &comp)
			if err != nil {
				logger.Error(err, "failed to update composition labels before deletion", "compositionName", comp.Name, "compositionNamespace", comp.Namespace)
				return false, fmt.Errorf("updating composition labels: %w", err)
			}

			logger.Info("labeled composition before deleting it", "compositionName", comp.Name, "compositionNamespace", comp.Namespace)
			return true, nil
		}

		// Delete the Composition because its Variation was removed,
		// or its Symphony is being deleted and the Composition has already been labeled.
		err := c.client.Delete(ctx, &comp)
		if err != nil {
			logger.Error(err, "failed to delete composition", "compositionName", comp.Name, "compositionNamespace", comp.Namespace)
			return false, fmt.Errorf("cleaning up composition: %w", err)
		}

		logger.Info("deleted composition", "compositionName", comp.Name, "compositionNamespace", comp.Namespace)
		return true, nil
	}

	// Delete any duplicates we may have created in the past - leave the oldest one
	for synthName, comps := range existingBySynthName {
		if len(comps) < 2 {
			continue
		}

		logger.Info("found duplicate compositions for synthesizer", "synthesizerName", synthName, "duplicateCount", len(comps))
		sort.Slice(comps, func(i, j int) bool {
			return comps[i].
				CreationTimestamp.
				Before(&comps[j].CreationTimestamp)
		})

		err := c.client.Delete(ctx, comps[0])
		if err != nil {
			logger.Error(err, "failed to delete duplicate composition", "compositionName", comps[0].Name, "compositionNamespace", comps[0].Namespace)
			return false, fmt.Errorf("deleting duplicate composition: %w", err)
		}

		logger.Info("deleted composition because it's a duplicate", "compositionName", comps[0].Name, "compositionNamespace", comps[0].Namespace)
		return true, nil
	}

	return false, nil
}

// Create or update Compositions for all Variations in the Symphony spec, respecting dependency order.
func (c *symphonyController) reconcileForward(ctx context.Context, symph *apiv1.Symphony, comps *apiv1.CompositionList) (modified bool, err error) {
	logger := logr.FromContextOrDiscard(ctx)

	// Prune any annotations that are currently set to empty strings.
	// This happens before populating other values to enable workflows where an annotation can only be set on (at most) one composition.
	for _, variation := range symph.Spec.Variations {
		idx := slices.IndexFunc(comps.Items, func(existing apiv1.Composition) bool {
			return existing.Spec.Synthesizer.Name == variation.Synthesizer.Name
		})
		if idx == -1 {
			logger.Info("variation has no existing composition, skipping annotation pruning", "synthesizerName", variation.Synthesizer.Name)
			continue // composition doesn't exist yet, nothing to remove
		}

		existing := &comps.Items[idx]
		if pruneAnnotations(&variation, existing) {
			logger.Info("pruning empty annotations from composition", "compositionName", existing.Name, "compositionNamespace", existing.Namespace, "synthesizerName", variation.Synthesizer.Name)
			err := c.client.Update(ctx, existing)
			if err != nil {
				logger.Error(err, "failed to prune annotations from composition", "compositionName", existing.Name, "compositionNamespace", existing.Namespace)
				return false, fmt.Errorf("pruning annotations: %w", err)
			}
			logger.Info("pruned annotations from composition", "compositionName", existing.Name, "compositionNamespace", existing.Namespace)

			return true, nil
		}

		if existing.DeletionTimestamp == nil {
			changed, err := c.syncDisableReconciliation(ctx, &variation, existing)
			if err != nil {
				return false, err
			}
			modified = modified || changed
		}
	}

	// NEW: Build map of synthesizer name -> existing composition for dependency resolution
	compBySynth := make(map[string]*apiv1.Composition, len(comps.Items))
	for i := range comps.Items {
		compBySynth[comps.Items[i].Spec.Synthesizer.Name] = &comps.Items[i]
	}

	// Sort variations so dependencies come first; detect cycles as a byproduct
	sortedVariations, cyclicSynths := topoSortVariations(symph.Spec.Variations)
	for synthName := range cyclicSynths {
		logger.Error(fmt.Errorf("circular dependency detected in variation"),
			"skipping variation",
			"synthesizerName", synthName)
	}

	// Sync forward (create/update) — process ALL variations in dependency order
	for _, variation := range sortedVariations {
		comp := &apiv1.Composition{}
		comp.Namespace = symph.Namespace
		comp.GenerateName = variation.Synthesizer.Name + "-"
		comp.Spec.Bindings = getBindings(symph, &variation)
		comp.Spec.Synthesizer = variation.Synthesizer
		comp.Spec.SynthesisEnv = getSynthesisEnv(symph, &variation)
		comp.Labels = variation.Labels
		comp.Annotations = variation.Annotations

		// Resolve variation dependencies to composition dependencies. If the dependent composition does not exist yet
		// DO NOT CREATE the current composition as it might lead to race condition and ordering not being respected
		var validDeps []apiv1.VariationDependency
		for _, dep := range variation.DependsOn {
			if dep.Synthesizer == "" {
				logger.Error(fmt.Errorf("No Variation Dependency Synthesizer"),
					"Error: variation dependency has no synthesizer set, dependency will be ignored",
					"synthesizerName", variation.Synthesizer.Name)
				continue
			}

			validDeps = append(validDeps, dep)
		}

		deps, allresolved := resolveVariationDeps(validDeps, compBySynth)

		comp.Spec.DependsOn = deps
		idx := slices.IndexFunc(comps.Items, func(existing apiv1.Composition) bool {
			return existing.Spec.Synthesizer.Name == variation.Synthesizer.Name
		})

		// Safety fallback: with topological sort this should not trigger since
		// dependencies are processed first, but guards against edge cases like
		// a failed Create earlier in the loop.
		if !allresolved {
			if idx == -1 {
				logger.Error(fmt.Errorf("not all synthesizer-based dependencies resolved yet"),
					"skipping composition creation",
					"synthesizerName", variation.Synthesizer.Name)
			} else {
				logger.Error(fmt.Errorf("not all synthesizer-based dependencies resolved yet"),
					"skipping composition update",
					"synthesizerName", variation.Synthesizer.Name,
					"compositionName", comps.Items[idx].Name)
			}

			continue
		}

		err := controllerutil.SetControllerReference(symph, comp, c.client.Scheme())
		if err != nil {
			logger.Error(err, "failed to set controller reference", "synthesizerName", variation.Synthesizer.Name)
			return false, fmt.Errorf("setting composition's controller: %w", err)
		}
		logger := logger.WithValues("compositionName", comp.Name, "compositionNamespace", comp.Namespace,
			"operationID", comp.GetAzureOperationID(), "operationOrigin", comp.GetAzureOperationOrigin())

		// If the composition does not already exist, create it.
		if idx == -1 {
			// Assumption to ensure idx == -1 works correctly.
			// noCacheClient.List returns all compositions in the namespace, which under the below assumptions is correct.
			// Need to revisit if any of the below assumptions change.
			// 1. One symphony per namespace
			// 2. No standalone compositions in the namespace
			// 3. No cross-symphony dependency references
			err := c.noCacheClient.List(ctx, comps, client.InNamespace(symph.Namespace))
			if err != nil {
				logger.Error(err, "failed to list compositions without cache", "synthesizerName", variation.Synthesizer.Name)
				return false, fmt.Errorf("listing existing compositions without cache: %w", err)
			}

			for _, cur := range comps.Items {
				owner := metav1.GetControllerOf(&cur)
				if owner != nil && owner.UID == symph.UID && cur.Spec.Synthesizer.Name == variation.Synthesizer.Name {
					logger.Error(nil, "stale cache detected - composition already exists", "compositionName", cur.Name, "compositionNamespace", cur.Namespace, "synthesizerName", variation.Synthesizer.Name)
					return false, fmt.Errorf("stale cache - composition already exists")
				}
			}

			logger.Info("creating new composition for variation", "synthesizerName", variation.Synthesizer.Name, "generateName", comp.GenerateName)
			err = c.client.Create(ctx, comp)
			if k8serrors.IsForbidden(err) && k8serrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
				logger.Info("skipping composition creation because the namespace is being terminated")
				return false, nil
			}

			if err != nil {
				logger.Error(err, "failed to create composition", "synthesizerName", variation.Synthesizer.Name)
				return false, fmt.Errorf("creating composition: %w", err)
			}

			logger.Info("created composition for symphony", "compositionName", comp.Name, "synthesizerName", variation.Synthesizer.Name)
			// Add to compBySynth so later iterations can resolve deps on this composition
			compBySynth[variation.Synthesizer.Name] = comp
			modified = true
			continue
		}

		// Compare if the existing composition matches the desired variation
		existing := comps.Items[idx]
		if equality.Semantic.DeepEqual(comp.Spec, existing.Spec) && !coalesceMetadata(&variation, &existing) {
			continue // already matches
		}

		// Update the existing composition to match the desired variation.
		logger.Info("updating composition to match variation", "compositionName", existing.Name, "compositionNamespace", existing.Namespace, "synthesizerName", variation.Synthesizer.Name)
		existing.Spec = comp.Spec
		err = c.client.Update(ctx, &existing)
		if err != nil {
			logger.Error(err, "failed to update composition", "compositionName", existing.Name, "compositionNamespace", existing.Namespace, "synthesizerName", variation.Synthesizer.Name)
			return false, fmt.Errorf("updating existing composition: %w", err)
		}

		logger.Info("updated composition because its variation changed")
		modified = true
	}

	return modified, nil
}

func (c *symphonyController) syncStatus(ctx context.Context, symph *apiv1.Symphony, comps *apiv1.CompositionList) error {
	logger := logr.FromContextOrDiscard(ctx)

	newStatus := c.buildStatus(symph, comps)
	if equality.Semantic.DeepEqual(newStatus, symph.Status) {
		return nil
	}

	copy := symph.DeepCopy()
	copy.Status = newStatus
	logger.Info("syncing symphony status")
	if err := c.client.Status().Patch(ctx, copy, client.MergeFrom(symph)); err != nil {
		return fmt.Errorf("syncing status: %w", err)
	}

	logger.V(1).Info("sync'd symphony status", "ready", newStatus.Ready != nil, "reconciled", newStatus.Reconciled != nil, "synthesized", newStatus.Synthesized != nil)
	return nil
}

func (c *symphonyController) buildStatus(symph *apiv1.Symphony, comps *apiv1.CompositionList) apiv1.SymphonyStatus {
	newStatus := apiv1.SymphonyStatus{
		ObservedGeneration: symph.Generation,
	}
	synthMap := map[string]struct{}{}

	optionalSynths := make(map[string]struct{})
	for _, variation := range symph.Spec.Variations {
		if variation.Optional {
			optionalSynths[variation.Synthesizer.Name] = struct{}{}
		}
	}

	for _, comp := range comps.Items {
		synthMap[comp.Spec.Synthesizer.Name] = struct{}{}

		if _, ok := optionalSynths[comp.Spec.Synthesizer.Name]; ok {
			continue
		}

		syn := comp.Status.CurrentSynthesis
		if syn == nil {
			continue
		}

		if newStatus.Ready.Before(syn.Ready) || newStatus.Ready == nil {
			newStatus.Ready = syn.Ready
		}

		if newStatus.Reconciled.Before(syn.Reconciled) || newStatus.Reconciled == nil {
			newStatus.Reconciled = syn.Reconciled
		}

		if newStatus.Synthesized.Before(syn.Synthesized) || newStatus.Synthesized == nil {
			newStatus.Synthesized = syn.Synthesized
		}
	}

	// Status should be nil for any states that haven't been reached by all compositions
	for _, comp := range comps.Items {
		if _, ok := optionalSynths[comp.Spec.Synthesizer.Name]; ok {
			continue
		}

		syn := comp.Status.CurrentSynthesis
		synInvalid := syn == nil || syn.ObservedCompositionGeneration != comp.Generation || comp.DeletionTimestamp != nil

		if synInvalid || syn.Ready == nil {
			newStatus.Ready = nil
		}
		if synInvalid || syn.Reconciled == nil {
			newStatus.Reconciled = nil
		}
		if synInvalid || syn.Synthesized == nil {
			newStatus.Synthesized = nil
		}
	}

	return newStatus
}

// getBindings generates the bindings for a variation given it's symphony.
// Bindings specified by a variation take precedence over the symphony.
func getBindings(symph *apiv1.Symphony, vrn *apiv1.Variation) []apiv1.Binding {
	res := append([]apiv1.Binding(nil), symph.Spec.Bindings...)
	for _, bnd := range vrn.Bindings {
		i := slices.IndexFunc(res, func(b apiv1.Binding) bool { return b.Key == bnd.Key })
		if i >= 0 {
			res[i] = bnd
		} else {
			res = append(res, bnd)
		}
	}
	deduped := []apiv1.Binding{}
	for i, bnd := range res {
		j := slices.IndexFunc(res, func(b apiv1.Binding) bool { return b.Key == bnd.Key })
		if i > j {
			continue // duplicate
		}
		deduped = append(deduped, bnd)
	}
	return deduped
}

func getSynthesisEnv(symph *apiv1.Symphony, vrn *apiv1.Variation) []apiv1.EnvVar {
	res := append([]apiv1.EnvVar(nil), vrn.SynthesisEnv...)
	for _, evar := range symph.Spec.SynthesisEnv {
		i := slices.IndexFunc(res, func(e apiv1.EnvVar) bool {
			return evar.Name == e.Name
		})
		// Only use symhony var if the variation didn't specify it.
		if i == -1 {
			res = append(res, evar)
		}
	}
	return res
}

func coalesceMetadata(variation *apiv1.Variation, existing *apiv1.Composition) bool {
	var metaChanged bool

	if existing.Labels == nil {
		existing.Labels = map[string]string{}
	}
	for key, val := range variation.Labels {
		if val == "" {
			if _, exists := existing.Labels[key]; exists {
				metaChanged = true
				delete(existing.Labels, key)
			}
			continue
		}
		if existing.Labels[key] != val {
			metaChanged = true
		}
		existing.Labels[key] = val
	}

	if existing.Annotations == nil {
		existing.Annotations = map[string]string{}
	}
	for key, val := range variation.Annotations {
		if val == "" {
			// Skip empty string annotations
			// They've already been removed from the composition by pruneAnnotations
			continue
		}
		if existing.Annotations[key] != val {
			metaChanged = true
			existing.Annotations[key] = val
		}
	}
	return metaChanged
}

func pruneAnnotations(variation *apiv1.Variation, existing *apiv1.Composition) bool {
	if existing.Annotations == nil {
		return false
	}

	var changed bool
	for key, val := range variation.Annotations {
		if val == "" {
			if _, exists := existing.Annotations[key]; exists {
				changed = true
				delete(existing.Annotations, key)
			}
		}
	}

	return changed
}

func resolveVariationDeps(varDeps []apiv1.VariationDependency, compBySynth map[string]*apiv1.Composition) ([]apiv1.CompositionDependency, bool) {
	if len(varDeps) == 0 {
		return nil, true
	}

	allResolved := true
	var resolved []apiv1.CompositionDependency
	for _, dep := range varDeps {
		target, ok := compBySynth[dep.Synthesizer]
		if !ok {
			allResolved = false
			continue // composition does not exist yet - will resolve on next reconcile
		}
		resolved = append(resolved, apiv1.CompositionDependency{
			Name:      target.Name,
			Namespace: target.Namespace,
		})

	}
	return resolved, allResolved
}
