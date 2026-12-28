package execution

import (
	"context"
	"fmt"
	"time"

	apiv1 "github.com/Azure/eno/api/v1"
	"github.com/Azure/eno/internal/inputs"
	"github.com/Azure/eno/internal/resource"
	krmv1 "github.com/Azure/eno/pkg/krm/functions/api/v1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// maxSliceJsonBytes is the max sum of a resource slice's manifests.
const maxSliceJsonBytes = resource.MaxSliceJSONBytes

type Executor struct {
	Reader  client.Reader
	Writer  client.Client
	Handler SynthesizerHandle
}

func (e *Executor) Synthesize(ctx context.Context, env *Env) error {
	logger := logr.FromContextOrDiscard(ctx).WithValues(
		"synthesisUUID", env.SynthesisUUID,
		"compositionName", env.CompositionName,
		"compositionNamespace", env.CompositionNamespace,
	)
	ctx = logr.NewContext(ctx, logger)
	logger.Info("starting synthesis")

	comp := &apiv1.Composition{}
	comp.Name = env.CompositionName
	comp.Namespace = env.CompositionNamespace

	err := e.Reader.Get(ctx, client.ObjectKeyFromObject(comp), comp)
	if err != nil {
		logger.Error(err, "unable to fetch composition")
		return fmt.Errorf("fetching composition: %w", err)
	}

	syn := &apiv1.Synthesizer{}
	syn.Name = comp.Spec.Synthesizer.Name
	logger = logger.WithValues("synthesizerName", syn.Name)
	ctx = logr.NewContext(ctx, logger)
	err = e.Reader.Get(ctx, client.ObjectKeyFromObject(syn), syn)
	if err != nil {
		logger.Error(err, "unable to fetch synthesizer")
		return fmt.Errorf("fetching synthesizer: %w", err)
	}

	logger = logger.WithValues("compositionName", comp.Name, "compositionNamespace", comp.Namespace, "synthesizerName", syn.Name,
		"operationID", comp.GetAzureOperationID(), "operationOrigin", comp.GetAzureOperationOrigin())
	ctx = logr.NewContext(ctx, logger)
	logger.Info("fetched composition and synthesizer resources")

	if reason, skip := skipSynthesis(comp, syn, env); skip {
		logger.Info("synthesis is no longer relevant - skipping", "reason", reason)
		return nil
	}

	logger.Info("building synthesizer input")
	input, revs, err := e.buildPodInput(ctx, comp, syn)
	if err != nil {
		logger.Error(err, "unable to build synthesizer input")
		return fmt.Errorf("building synthesizer input: %w", err)
	}

	logger.Info("executing synthesizer")
	var sliceRefs []*apiv1.ResourceSliceRef
	var recoveryRequired bool

	output, err := e.Handler(ctx, syn, input)
	if err != nil {
		logger.Error(err, "unable to execute synthesizer")

		output = &krmv1.ResourceList{Results: []*krmv1.Result{{
			Message:  "Synthesizer error: " + err.Error(),
			Severity: krmv1.ResultSeverityError,
		}}}

		if err := e.updateComposition(ctx, env, comp, syn, sliceRefs, false, revs, output); err != nil {
			logger.Error(err, "unable to update composition with synthesizer error")
			return err
		}
		return err
	}

	err = findResultError(output)
	logger.Info("validating synthesized resources")
	if err := e.preflightValidateResources(output); err != nil {
		logger.Error(err, "preflight validation failed for synthesized resources")
		return err
	}
	if err == nil {
		logger.Info("writing resource slices")
		sliceRefs, recoveryRequired, err = e.writeSlices(ctx, comp, env.SynthesisUUID, output)
		if errors.IsForbidden(err) && errors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
			logger.Info("composition namespace is terminating - abandoning synthesis")
			return nil
		}
		if err != nil {
			logger.Error(err, "failed to write resource slices")
			return err
		}
	}

	logger.Info("updating composition status")
	if err := e.updateComposition(ctx, env, comp, syn, sliceRefs, recoveryRequired, revs, output); err != nil {
		logger.Error(err, "failed to update composition status after synthesis")
		return err
	}
	logger.Info("synthesis completed successfully")
	return err
}

func (e *Executor) buildPodInput(ctx context.Context, comp *apiv1.Composition, syn *apiv1.Synthesizer) (*krmv1.ResourceList, []apiv1.InputRevisions, error) {
	logger := logr.FromContextOrDiscard(ctx)
	bindings := map[string]*apiv1.Binding{}
	for _, b := range comp.Spec.Bindings {
		b := b
		bindings[b.Key] = &b
	}

	rl := &krmv1.ResourceList{
		Kind:       krmv1.ResourceListKind,
		APIVersion: krmv1.SchemeGroupVersion.String(),
		FunctionConfig: &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion":   "v1",
				"kind":         "ConfigMap",
				"optionalRefs": []string{},
			},
		},
	}
	revs := []apiv1.InputRevisions{}
	for _, r := range syn.Spec.Refs {
		key := r.Key

		// Track all optional refs in FunctionConfig
		if r.Optional {
			optRefs, _, _ := unstructured.NestedStringSlice(rl.FunctionConfig.Object, "optionalRefs")
			optRefs = append(optRefs, key)
			unstructured.SetNestedStringSlice(rl.FunctionConfig.Object, optRefs, "optionalRefs")
		}

		// Get the resource
		start := time.Now()
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.GroupVersionKind{Group: r.Resource.Group, Version: r.Resource.Version, Kind: r.Resource.Kind})
		b, ok := bindings[key]
		switch {
		case r.Resource.Name != "":
			// Implicit binding: the synthesizer's ref takes precedence over any composition binding.
			obj.SetName(r.Resource.Name)
			obj.SetNamespace(r.Resource.Namespace)
			if ok {
				logger.Info("ignoring composition binding for ref with implicit binding", "key", key, "bindingName", b.Resource.Name, "bindingNamespace", b.Resource.Namespace)
			}
		case ok:
			obj.SetName(b.Resource.Name)
			obj.SetNamespace(b.Resource.Namespace)
		default:
			// Unbound ref: nothing names a resource. The scheduler only lets optional refs get here unbound.
			if r.Optional {
				logger.V(1).Info("skipping optional input with no binding", "key", key)
				continue
			}
			logger.Error(nil, "no binding for required input reference", "key", key)
			return nil, nil, fmt.Errorf("no binding for required ref %q", key)
		}

		err := e.Reader.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		if err != nil {
			// If the ref is optional and the resource is not found, skip it
			if r.Optional && errors.IsNotFound(err) {
				logger.V(1).Info("skipping optional input that was not found", "key", key)
				continue
			}
			logger.Error(err, "failed to get resource for input reference", "key", key, "name", obj.GetName(), "namespace", obj.GetNamespace())
			return nil, nil, fmt.Errorf("getting resource for ref %q: %w", key, err)
		}
		anno := obj.GetAnnotations()
		if anno == nil {
			anno = map[string]string{}
		}
		anno["eno.azure.io/input-key"] = key
		obj.SetAnnotations(anno)
		rl.Items = append(rl.Items, obj)
		logger.Info("retrieved input", "key", key, "latency", time.Since(start).Abs().Milliseconds())

		// Store the revision to be written to the synthesis status later
		revs = append(revs, *apiv1.NewInputRevisions(obj, key))
	}

	logger.Info("completed building synthesizer input", "inputCount", len(rl.Items))
	return rl, revs, nil
}

func (e *Executor) preflightValidateResources(rl *krmv1.ResourceList) error {
	for i, obj := range rl.Items {
		_, err := resource.FromUnstructured(obj)
		if err != nil {
			return fmt.Errorf("parsing resource at index %d: %w", i, err)
		}
	}
	return nil
}

func (e *Executor) writeSlices(ctx context.Context, comp *apiv1.Composition, synthesisUUID string, rl *krmv1.ResourceList) ([]*apiv1.ResourceSliceRef, bool, error) {
	logger := logr.FromContextOrDiscard(ctx)

	previous, recoveryRequired, err := e.fetchCurrentSynthesisResSlices(ctx, comp)
	if err != nil {
		logger.Error(err, "failed to fetch previous resource slices")
		return nil, false, err
	}

	slices, err := resource.Slice(comp, synthesisUUID, previous, rl.Items, maxSliceJsonBytes)
	if err != nil {
		logger.Error(err, "failed to slice resources", "maxSliceBytes", maxSliceJsonBytes, "resourceCount", len(rl.Items))
		return nil, false, err
	}

	sliceRefs := make([]*apiv1.ResourceSliceRef, len(slices))
	for i, slice := range slices {
		start := time.Now()

		err = e.writeResourceSlice(ctx, slice)
		if err != nil {
			logger.Error(err, "failed to write resource slice", "sliceIndex", i)
			return nil, false, fmt.Errorf("creating resource slice %d: %w", i, err)
		}

		logger.V(1).Info("wrote resource slice", "resourceSliceName", slice.Name, "latency", time.Since(start).Milliseconds())
		sliceRefs[i] = &apiv1.ResourceSliceRef{Name: slice.Name}
	}

	return sliceRefs, recoveryRequired, nil
}

// fetchCurrentSynthesisResSlices retrieves available history from the current synthesis and reports whether tombstone recovery is required. Publication moves this synthesis to previous.
func (e *Executor) fetchCurrentSynthesisResSlices(ctx context.Context, comp *apiv1.Composition) ([]*apiv1.ResourceSlice, bool, error) {
	logger := logr.FromContextOrDiscard(ctx).WithValues(
		"compositionName", comp.Name,
		"compositionNamespace", comp.Namespace,
	)
	current := comp.Status.CurrentSynthesis
	if current == nil {
		logger.Info("no current synthesis; resources outside recorded history may require tombstone recovery")
		return nil, true, nil
	}

	recoveryRequired := current.TombstoneRecoveryRequired && !current.IsTombstoneRecoveryFinished()
	// Skipping recovery releases readiness but does not resolve missing history.
	if decision := current.TombstoneRecoveryStatus; current.TombstoneRecoveryRequired &&
		decision != nil && decision.Reason == apiv1.TombstoneRecoveryOperatorNotEnabled {
		recoveryRequired = true
	}
	logger = logger.WithValues("currentSynthesisUUID", current.UUID)
	slices := []*apiv1.ResourceSlice{}

	for index, ref := range current.ResourceSlices {
		if ref == nil || ref.Name == "" {
			recoveryRequired = true
			logger.Info("current synthesis slice reference has no name; skipping",
				"referenceIndex", index)
			continue
		}

		slice := &apiv1.ResourceSlice{}
		err := e.Reader.Get(ctx, client.ObjectKey{
			Namespace: comp.Namespace,
			Name:      ref.Name,
		}, slice)
		if errors.IsNotFound(err) {
			recoveryRequired = true
			logger.Info("current synthesis slice missing; skipping",
				"resourceSliceName", ref.Name)
			continue
		}
		if err != nil {
			return nil, false, fmt.Errorf("reading current synthesis ResourceSlice [%q] failed [%w]",
				ref.Name, err)
		}
		slices = append(slices, slice)
	}

	return slices, recoveryRequired, nil
}

func (e *Executor) writeResourceSlice(ctx context.Context, slice *apiv1.ResourceSlice) error {
	var bytes int
	for _, res := range slice.Spec.Resources {
		bytes += len(res.Manifest)
	}

	// We retry on request timeouts to avoid the overhead of re-synthesizing in cases where we're sometimes unable to reach apiserver
	return retry.OnError(retry.DefaultRetry, errors.IsServerTimeout, func() error {
		err := e.Writer.Create(ctx, slice)
		if err != nil {
			logr.FromContextOrDiscard(ctx).Error(err, "error while creating resource slice - will retry later")
			return err
		}
		return nil
	})
}

func (e *Executor) updateComposition(ctx context.Context, env *Env, oldComp *apiv1.Composition, syn *apiv1.Synthesizer, refs []*apiv1.ResourceSliceRef, recoveryRequired bool,
	revs []apiv1.InputRevisions, rl *krmv1.ResourceList) error {
	logger := logr.FromContextOrDiscard(ctx)
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		comp := &apiv1.Composition{}
		err := e.Reader.Get(ctx, client.ObjectKeyFromObject(oldComp), comp)
		if err != nil {
			logger.Error(err, "failed to get composition for status update")
			return err
		}

		now := metav1.Now()
		comp.Status.InFlightSynthesis.Synthesized = &now
		comp.Status.InFlightSynthesis.ResourceSlices = refs
		comp.Status.InFlightSynthesis.ObservedSynthesizerGeneration = syn.Generation
		comp.Status.InFlightSynthesis.InputRevisions = revs
		comp.Status.InFlightSynthesis.Results = nil
		for _, result := range rl.Results {
			comp.Status.InFlightSynthesis.Results = append(comp.Status.InFlightSynthesis.Results, apiv1.Result{
				Message:  result.Message,
				Severity: result.Severity,
				Tags:     result.Tags,
			})
		}

		if reason, skip := skipSynthesis(comp, syn, env); skip {
			logger.Info("synthesis is no longer relevant - discarding its output", "reason", reason)
			return nil
		}

		// Swap pending->current->previous syntheses
		if findResultError(rl) == nil {
			comp.Status.InFlightSynthesis.TombstoneRecoveryRequired = recoveryRequired
			comp.Status.PreviousSynthesis = comp.Status.CurrentSynthesis
			comp.Status.CurrentSynthesis = comp.Status.InFlightSynthesis
			comp.Status.InFlightSynthesis = nil
		}

		err = e.Writer.Status().Update(ctx, comp)
		if err != nil {
			logger.Error(err, "failed to update composition status")
			return err
		}

		logger.Info("composition status has been updated following successful synthesis")
		return nil
	})
}

func skipSynthesis(comp *apiv1.Composition, syn *apiv1.Synthesizer, env *Env) (string, bool) {
	synthesis := comp.Status.InFlightSynthesis
	if synthesis == nil {
		return "MissingSynthesis", true
	}
	if synthesis.UUID != env.SynthesisUUID {
		return "UUIDMismatch", true
	}
	if synthesis.Canceled != nil {
		return "SynthesisCanceled", true
	}
	if inputs.OutOfLockstep(syn, comp, synthesis.InputRevisions) {
		return "InputsOutOfLockstep", true
	}
	if env.Image != "" && env.Image != syn.Spec.Image {
		return "ImageMismatch", true
	}
	return "", false
}

func findResultError(rl *krmv1.ResourceList) error {
	if rl == nil {
		return nil
	}
	for _, res := range rl.Results {
		if res.Severity == krmv1.ResultSeverityError {
			return fmt.Errorf("result: %s", res.Message)
		}
	}
	return nil
}
