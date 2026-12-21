package composition

import (
	"context"
	"fmt"
	"time"

	apiv1 "github.com/Azure/eno/api/v1"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reconcileDisableReconciliation removes eno.azure.io/disable-reconciliation-until once it has expired.
// It returns how long until the pause expires, or zero when there is no pending expiry.
// The reconciler stops honoring an expired pause on its own, so removing the annotation is only cleanup.
func (c *compositionController) reconcileDisableReconciliation(ctx context.Context, comp *apiv1.Composition, now time.Time) (modified bool, remaining time.Duration, err error) {
	val, ok := comp.Annotations[apiv1.DisableReconciliationUntilAnnotation]
	if !ok {
		return false, 0, nil
	}

	logger := logr.FromContextOrDiscard(ctx)
	until, err := apiv1.ParseDisableReconciliationUntil(val)
	if err != nil {
		logger.Error(err, "invalid eno.azure.io/disable-reconciliation-until - reconciliation is not paused")
		return false, 0, nil
	}
	if now.Before(until) {
		return false, until.Sub(now), nil
	}

	// The Symphony controller would immediately restore an annotation set by its variation, so leave it for the Symphony owner to remove.
	owned, err := c.symphonySetsDisableReconciliationUntil(ctx, comp)
	if err != nil || owned {
		return false, 0, err
	}

	before := comp.DeepCopy()
	delete(comp.Annotations, apiv1.DisableReconciliationUntilAnnotation)
	// Don't remove a pause that was extended after we read the Composition.
	if err := c.client.Patch(ctx, comp, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, 0, fmt.Errorf("removing expired eno.azure.io/disable-reconciliation-until: %w", err)
	}
	logger.Info("reconciliation pause expired - removed eno.azure.io/disable-reconciliation-until", "value", val, "disableUntil", until)
	return true, 0, nil
}

func (c *compositionController) symphonySetsDisableReconciliationUntil(ctx context.Context, comp *apiv1.Composition) (bool, error) {
	owner := metav1.GetControllerOf(comp)
	if owner == nil || owner.Kind != "Symphony" {
		return false, nil
	}

	symph := &apiv1.Symphony{}
	err := c.client.Get(ctx, client.ObjectKey{Name: owner.Name, Namespace: comp.Namespace}, symph)
	if errors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("getting owning symphony: %w", err)
	}

	for _, variation := range symph.Spec.Variations {
		if variation.Synthesizer.Name == comp.Spec.Synthesizer.Name {
			_, ok := variation.Annotations[apiv1.DisableReconciliationUntilAnnotation]
			return ok, nil
		}
	}
	return false, nil
}
