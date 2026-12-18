package symphony

import (
	"context"
	"fmt"
	"time"

	apiv1 "github.com/Azure/eno/api/v1"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	disableReconciliationKey      = "eno.azure.io/disable-reconciliation"
	disableReconciliationUntilKey = "eno.azure.io/disable-reconciliation-until"

	// defaultDisableReconciliationDuration applies when a Composition doesn't specify an expiry.
	defaultDisableReconciliationDuration = 7 * 24 * time.Hour
)

func symphonyOwnsDisableReconciliation(variation *apiv1.Variation) bool {
	// Even an empty value belongs to the variation: pruneAnnotations removes that key.
	_, ownsDisable := variation.Annotations[disableReconciliationKey]
	_, ownsUntil := variation.Annotations[disableReconciliationUntilKey]
	return ownsDisable || ownsUntil
}

func (c *symphonyController) syncDisableReconciliation(ctx context.Context, variation *apiv1.Variation, comp *apiv1.Composition) (bool, error) {
	// The Symphony variation owns the annotations; clear any stale manual disable status.
	if symphonyOwnsDisableReconciliation(variation) {
		return c.syncDisableReconciliationStatus(ctx, comp, nil)
	}

	// Reconciliation is enabled and there is no expiry annotation to clean up.
	if _, hasUntil := comp.Annotations[disableReconciliationUntilKey]; comp.Annotations[disableReconciliationKey] != "true" && !hasUntil {
		return c.syncDisableReconciliationStatus(ctx, comp, nil)
	}

	logger := logr.FromContextOrDiscard(ctx).WithValues("compositionName", comp.Name, "compositionNamespace", comp.Namespace)
	before := comp.DeepCopy()
	desired, annotationsChanged := updateDisableReconciliation(logger, comp, time.Now())
	if annotationsChanged {
		// Don't remove a pause that was extended after we read the Composition.
		patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
		if err := c.client.Patch(ctx, comp, patch); err != nil {
			return false, fmt.Errorf("patching composition pause annotations: %w", err)
		}
	}

	statusChanged, err := c.syncDisableReconciliationStatus(ctx, comp, desired)
	return annotationsChanged || statusChanged, err
}

// updateDisableReconciliation updates the Composition's annotations in memory and returns the desired status.disableReconciliation.
func updateDisableReconciliation(logger logr.Logger, comp *apiv1.Composition, now time.Time) (status *apiv1.DisableReconciliationStatus, annotationsChanged bool) {
	anno := comp.GetAnnotations()
	untilStr, hasUntil := anno[disableReconciliationUntilKey]

	if anno[disableReconciliationKey] == "true" {
		status = &apiv1.DisableReconciliationStatus{Disabled: true}
		// Without an expiry annotation, a status whose deadline has passed is left over from an expired pause whose status cleanup didn't finish, so treat this as a new pause instead of expiring it immediately.
		if s := comp.Status.DisableReconciliation; s != nil && !s.DisableReconciliationFirstObservedTime.IsZero() && (hasUntil || s.DisableUntil == nil || now.Before(s.DisableUntil.Time)) {
			status.DisableReconciliationFirstObservedTime = s.DisableReconciliationFirstObservedTime
		} else {
			status.DisableReconciliationFirstObservedTime = metav1.NewTime(now.UTC().Truncate(time.Second))
		}

		var until time.Time
		if hasUntil {
			parsed, err := time.Parse(time.RFC3339, untilStr)
			if err != nil {
				logger.Error(err, "invalid reconciliation pause expiry; keeping reconciliation disabled", "value", untilStr)
				return status, false
			}
			until = parsed
		} else {
			until = status.DisableReconciliationFirstObservedTime.Add(defaultDisableReconciliationDuration).UTC()
			anno[disableReconciliationUntilKey] = until.Format(time.RFC3339)
			annotationsChanged = true
			logger.Info("defaulting reconciliation pause expiry", "disableUntil", until)
		}

		if !now.Before(until) {
			delete(anno, disableReconciliationKey)
			delete(anno, disableReconciliationUntilKey)
			logger.Info("reconciliation pause expired - removing pause annotations")
			return nil, true
		}

		status.DisableUntil = &metav1.Time{Time: until.Truncate(time.Second)}
		return status, annotationsChanged
	}

	if hasUntil {
		delete(anno, disableReconciliationUntilKey)
		logger.Info("removing leftover reconciliation pause expiry annotation")
	}
	return nil, hasUntil
}

// syncDisableReconciliationStatus patches status.disableReconciliation when it differs from desired.
func (c *symphonyController) syncDisableReconciliationStatus(ctx context.Context, comp *apiv1.Composition, desired *apiv1.DisableReconciliationStatus) (bool, error) {
	logger := logr.FromContextOrDiscard(ctx)
	if equality.Semantic.DeepEqual(desired, comp.Status.DisableReconciliation) {
		return false, nil
	}

	before := comp.DeepCopy()
	comp.Status.DisableReconciliation = desired
	if err := c.client.Status().Patch(ctx, comp, client.MergeFrom(before)); err != nil {
		logger.Error(err, "failed to patch composition reconciliation pause status", "compositionName", comp.Name, "compositionNamespace", comp.Namespace)
		return false, fmt.Errorf("patching composition reconciliation pause status: %w", err)
	}

	if desired == nil {
		logger.Info("cleared composition reconciliation pause status", "compositionName", comp.Name, "compositionNamespace", comp.Namespace)
		return true, nil
	}

	if desired.DisableUntil != nil {
		until := desired.DisableUntil.Time
		logger.Info("reconciliation disabled until "+until.Format(time.RFC3339), "compositionName", comp.Name, "compositionNamespace", comp.Namespace, "disableReconciliationFirstObservedTime", desired.DisableReconciliationFirstObservedTime.Time, "disableUntil", until)
		if time.Until(until) > defaultDisableReconciliationDuration {
			logger.Info("WARNING: reconciliation pause expiry is more than 7 days away", "compositionName", comp.Name, "compositionNamespace", comp.Namespace, "disableUntil", until)
		}
	}
	return true, nil
}
